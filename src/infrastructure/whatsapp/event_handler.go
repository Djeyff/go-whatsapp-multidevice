package whatsapp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/websocket"
	"github.com/sirupsen/logrus"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// handler is the main event handler for WhatsApp events, scoped to a device instance.
func handler(ctx context.Context, instance *DeviceInstance, rawEvt any) {
	if instance == nil {
		return
	}

	// Ensure downstream handlers see the device context (used for device-scoped storage).
	ctx = ContextWithDevice(ctx, instance)

	chatStorageRepo := instance.GetChatStorage()
	client := instance.GetClient()

	switch evt := rawEvt.(type) {
	case *events.DeleteForMe:
		handleDeleteForMe(ctx, evt, chatStorageRepo, instance.JID(), client)
	case *events.AppStateSyncComplete:
		handleAppStateSyncComplete(ctx, client, evt)
	case *events.PairSuccess:
		if session := instance.PairingSession(); session != nil {
			session.MarkTerminal(PairingSessionPaired, "", time.Now())
		}
		instance.ClearPasskeyState()
		handlePairSuccess(ctx, evt)
	case *events.PairError:
		failActivePairing(instance, "pairing_error")
	case *events.PairPasskeyRequest:
		handlePairPasskeyRequest(ctx, instance, evt)
	case *events.PairPasskeyConfirmation:
		handlePairPasskeyConfirmation(ctx, instance, evt)
	case *events.PairPasskeyError:
		handlePairPasskeyError(ctx, instance, evt)
	case *events.LoggedOut:
		failActivePairing(instance, "logged_out")
		handleLoggedOut(ctx, instance, chatStorageRepo)
	case *events.Connected, *events.PushNameSetting:
		handleConnectionEvents(ctx, client, instance)
	case *events.StreamReplaced:
		handleStreamReplaced(ctx, instance)
	case *events.Disconnected:
		handleTransientDisconnect(ctx, instance)
	case *events.ConnectFailure:
		handleConnectFailure(ctx, instance, evt)
	case *events.ClientOutdated:
		failActivePairing(instance, "client_outdated")
		handleClientOutdated(ctx, instance, client)
	case *events.TemporaryBan:
		failActivePairing(instance, "temporary_ban")
		handleTemporaryBan(ctx, instance, evt)
	case *events.UndecryptableMessage:
		logUndecryptableMessage(instance, evt)
	case *events.Message:
		logDecryptRecovery(instance, evt)
		handleMessage(ctx, evt, chatStorageRepo, client)
	case *events.Receipt:
		handleReceipt(ctx, evt, instance.JID(), client)
	case *events.Archive:
		handleArchive(ctx, evt, chatStorageRepo, client)
	case *events.Presence:
		handlePresence(ctx, evt)
	case *events.ChatPresence:
		handleChatPresence(ctx, evt, instance.JID(), client)
	case *events.HistorySync:
		handleHistorySync(ctx, evt, chatStorageRepo, client)
	case *events.AppState:
		handleAppState(ctx, evt, instance.JID(), client)
	case *events.GroupInfo:
		handleGroupPictureChange(ctx, evt, instance.JID(), client)
		handleGroupInfo(ctx, evt, instance.JID(), client)
	case *events.JoinedGroup:
		handleJoinedGroup(ctx, evt, instance.JID(), client)
	case *events.NewsletterJoin:
		handleNewsletterJoin(ctx, evt, instance.JID(), client)
	case *events.NewsletterLeave:
		handleNewsletterLeave(ctx, evt, instance.JID(), client)
	case *events.NewsletterLiveUpdate:
		handleNewsletterLiveUpdate(ctx, evt, instance.JID(), client)
	case *events.NewsletterMuteChange:
		handleNewsletterMuteChange(ctx, evt, instance.JID(), client)
	case *events.CallOffer:
		handleCallOffer(ctx, evt, chatStorageRepo, instance.JID(), client)
	case *events.Picture:
		handlePicture(ctx, evt, instance.JID(), client)
	}

	instance.UpdateStateFromClient()
}

func handleDeleteForMe(ctx context.Context, evt *events.DeleteForMe, chatStorageRepo domainChatStorage.IChatStorageRepository, deviceID string, client *whatsmeow.Client) {
	log.Infof("Deleted message %s for %s", evt.MessageID, evt.SenderJID.String())

	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		deviceID = resolveMessageDeviceID(ctx, client)
	}
	if deviceID == "" {
		log.Warnf("Skipping DeleteForMe for message %s: missing device identity", evt.MessageID)
		return
	}

	message, err := chatStorageRepo.GetMessageByIDAndDevice(deviceID, evt.MessageID)
	if err != nil {
		log.Errorf("Failed to find message %s for deletion: %v", evt.MessageID, err)
		message = nil
	} else if message != nil {
		if err := chatStorageRepo.DeleteMessageByDevice(deviceID, evt.MessageID, message.ChatJID); err != nil {
			log.Errorf("Failed to delete message %s from database: %v", evt.MessageID, err)
		}
	}

	// The event is authoritative even when the original is outside local history.
	dispatchWebhookAsync(func() {
		webhookCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := forwardDeleteToWebhook(webhookCtx, evt, message, deviceID, client); err != nil {
			log.Errorf("Failed to forward delete event to webhook: %v", err)
		}
	})
}

func resolvePresenceOnConnect() (types.Presence, bool) {
	switch config.WhatsappPresenceOnConnect {
	case "available":
		return types.PresenceAvailable, false
	case "none":
		return "", true
	case "unavailable":
		return types.PresenceUnavailable, false
	default:
		return "", true
	}
}

func sendConfiguredPresence(ctx context.Context, client *whatsmeow.Client) {
	presence, skip := resolvePresenceOnConnect()
	if skip {
		log.Infof("Skipping presence on connect (configured: none)")
		return
	}
	if err := client.SendPresence(ctx, presence); err != nil {
		log.Warnf("Failed to send %s presence: %v", presence, err)
	} else {
		log.Infof("Marked self as %s", presence)
	}
}

func handleAppStateSyncComplete(_ context.Context, client *whatsmeow.Client, evt *events.AppStateSyncComplete) {
	if client == nil {
		return
	}
	if len(client.Store.PushName) > 0 && evt.Name == appstate.WAPatchCriticalBlock {
		sendConfiguredPresence(context.Background(), client)
	}
}

func handlePairSuccess(ctx context.Context, evt *events.PairSuccess) {
	websocket.Broadcast <- websocket.BroadcastMessage{
		Code:    "LOGIN_SUCCESS",
		Message: fmt.Sprintf("Successfully pair with %s", evt.ID.String()),
	}
	primaryDB, secondaryDB := getStoreContainers()
	syncKeysDevice(ctx, primaryDB, secondaryDB)
}

func handlePairPasskeyRequest(_ context.Context, instance *DeviceInstance, evt *events.PairPasskeyRequest) {
	if instance != nil {
		instance.SetPasskeyChallenge(evt.PublicKey)
	}
	websocket.Broadcast <- websocket.BroadcastMessage{
		Code:    "PASSKEY_REQUEST",
		Message: "Passkey pairing request received",
		Result:  evt.PublicKey,
	}
}

func handlePairPasskeyConfirmation(_ context.Context, instance *DeviceInstance, evt *events.PairPasskeyConfirmation) {
	if instance != nil {
		instance.SetPasskeyConfirmation(evt.Code, evt.SkipHandoffUX)
	}
	websocket.Broadcast <- websocket.BroadcastMessage{
		Code:    "PASSKEY_CONFIRMATION",
		Message: "Passkey pairing confirmation received",
		Result: map[string]any{
			"code":             evt.Code,
			"skip_handoff_ux":  evt.SkipHandoffUX,
			"skip_handoff_ux?": evt.SkipHandoffUX,
		},
	}
}

func handlePairPasskeyError(_ context.Context, instance *DeviceInstance, evt *events.PairPasskeyError) {
	if instance != nil {
		instance.ClearPasskeyState()
	}
	message := "Passkey pairing failed"
	if evt != nil && evt.Error != nil {
		message = evt.Error.Error()
	}
	websocket.Broadcast <- websocket.BroadcastMessage{
		Code:    "PASSKEY_ERROR",
		Message: message,
	}
}

func handleLoggedOut(ctx context.Context, instance *DeviceInstance, chatStorageRepo domainChatStorage.IChatStorageRepository) {
	logrus.Warnf("[REMOTE_LOGOUT] Received LoggedOut event for device %s - user logged out from phone", instance.ID())

	if client := instance.GetClient(); client != nil {
		client.Disconnect()
	}
	instance.SetState(domainDevice.DeviceStateLoggedOut)

	deviceID := instance.ID()
	notifySessionEvent(ctx, instance, "logged_out", "critical", "whatsapp_logged_out", "WhatsApp linked device was logged out remotely")
	instance.TriggerLoggedOut()

	websocket.Broadcast <- websocket.BroadcastMessage{
		Code:    "LOGOUT_COMPLETE",
		Message: "Remote logout cleanup completed - device marked logged_out",
		Result:  map[string]string{"device_id": deviceID},
	}
}

func handleConnectionEvents(_ context.Context, client *whatsmeow.Client, instance *DeviceInstance) {
	if client == nil {
		return
	}
	if instance != nil {
		instance.UpdateStateFromClient()
		MaybeTriggerReconnectBackfill(context.Background(), client, instance)

		// Persist updated JID/DisplayName to database after successful connection
		// Skip if instance.ID looks like a JID (auto-created device) to avoid recreating deleted duplicates
		if repo := instance.GetChatStorage(); repo != nil && !strings.Contains(instance.ID(), "@") {
			jid := instance.JID()
			displayName := instance.DisplayName()
			if jid != "" {
				if err := repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{
					DeviceID:    instance.ID(),
					DisplayName: displayName,
					JID:         jid,
					CreatedAt:   instance.CreatedAt(),
				}); err != nil {
					log.Warnf("Failed to persist device record for %s: %v", instance.ID(), err)
				}
			}
		}
	}
	if len(client.Store.PushName) == 0 {
		return
	}

	// Send configured presence when connecting and when the pushname is changed.
	// This makes sure that outgoing messages always have the right pushname.
	sendConfiguredPresence(context.Background(), client)
}

func failActivePairing(instance *DeviceInstance, reason string) {
	if instance == nil {
		return
	}
	if session := instance.PairingSession(); session != nil {
		if client := instance.GetClient(); client == nil || !client.IsLoggedIn() {
			session.MarkTerminal(PairingSessionFailed, reason, time.Now())
		}
	}
}

func handleStreamReplaced(ctx context.Context, instance *DeviceInstance) {
	if instance == nil {
		return
	}
	failActivePairing(instance, "stream_replaced")
	if client := instance.GetClient(); client != nil {
		client.Disconnect()
	}
	instance.SetState(domainDevice.DeviceStateDisconnected)
	NotifySessionEventSync(ctx, instance, "stream_replaced", "attention", "whatsapp_stream_replaced", "WhatsApp stream was replaced by another client")
}

func handleTransientDisconnect(ctx context.Context, instance *DeviceInstance) {
	if instance != nil {
		failActivePairing(instance, "disconnected")
		defaultReconnectBackfill.RecordDisconnect(instance.ID())
	}
	notifySessionEvent(ctx, instance, "disconnect", "info", "whatsapp_transient_disconnect", "WhatsApp websocket disconnected and may reconnect automatically")
}

func handleConnectFailure(ctx context.Context, instance *DeviceInstance, evt *events.ConnectFailure) {
	if evt == nil {
		return
	}
	reasonClass := fmt.Sprintf("connect_failure_%s", evt.Reason.NumberString())
	failActivePairing(instance, reasonClass)
	switch evt.Reason {
	case events.ConnectFailureTempBanned, events.ConnectFailureUnknownLogout:
		notifySessionEvent(ctx, instance, "ban_suspected", "critical", reasonClass, "WhatsApp returned an explicit ban-like connection failure")
	case events.ConnectFailureLoggedOut, events.ConnectFailureMainDeviceGone:
		notifySessionEvent(ctx, instance, "logged_out", "critical", reasonClass, "WhatsApp reported the linked session was logged out")
	default:
		notifySessionEvent(ctx, instance, "reconnect_blocked", "attention", reasonClass, "WhatsApp reconnect was blocked by an explicit connection failure")
	}
}

func handleTemporaryBan(ctx context.Context, instance *DeviceInstance, evt *events.TemporaryBan) {
	reasonClass := "temporary_ban"
	if evt != nil {
		reasonClass = fmt.Sprintf("temporary_ban_%d", int(evt.Code))
	}
	notifySessionEvent(ctx, instance, "ban_suspected", "critical", reasonClass, "WhatsApp reported a temporary ban state")
}

func handleReceipt(ctx context.Context, evt *events.Receipt, deviceID string, client *whatsmeow.Client) {
	sendReceipt := false
	switch evt.Type {
	case types.ReceiptTypeRead, types.ReceiptTypeReadSelf:
		sendReceipt = true
		log.Infof("%v was read by %s at %s: %+v", evt.MessageIDs, evt.SourceString(), evt.Timestamp, evt)
	case types.ReceiptTypeDelivered:
		sendReceipt = true
		log.Infof("%s was delivered to %s at %s: %+v", evt.MessageIDs[0], evt.SourceString(), evt.Timestamp, evt)
	}

	// Forward receipt (ack) event to webhook if configured
	// Note: Receipt events are not rate limited as they are critical for message delivery status
	if len(config.WhatsappWebhook) > 0 && sendReceipt {
		go func(e *events.Receipt, c *whatsmeow.Client) {
			webhookCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := forwardReceiptToWebhook(webhookCtx, e, deviceID, c); err != nil {
				logrus.Errorf("Failed to forward ack event to webhook: %v", err)
			}
		}(evt, client)
	}
}

func handlePresence(_ context.Context, evt *events.Presence) {
	if evt.Unavailable {
		if evt.LastSeen.IsZero() {
			log.Infof("%s is now offline", evt.From)
		} else {
			log.Infof("%s is now offline (last seen: %s)", evt.From, evt.LastSeen)
		}
	} else {
		log.Infof("%s is now online", evt.From)
	}
}

func handleAppState(ctx context.Context, evt *events.AppState, args ...any) {
	log.Debugf("App state event: %+v / %+v", evt.Index, evt.SyncActionValue)
	if !isLabelAppState(evt) {
		return
	}

	var deviceID string
	var client *whatsmeow.Client
	if len(args) > 0 {
		if value, ok := args[0].(string); ok {
			deviceID = value
		}
	}
	if len(args) > 1 {
		if value, ok := args[1].(*whatsmeow.Client); ok {
			client = value
		}
	}

	if len(config.WhatsappWebhook) == 0 && strings.TrimSpace(deviceID) == "" {
		return
	}

	go func() {
		webhookCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := forwardLabelAppStateToWebhook(webhookCtx, evt, deviceID, client); err != nil {
			logrus.Errorf("Failed to forward label app state event to webhook: %v", err)
		}
	}()
}

func handleGroupInfo(ctx context.Context, evt *events.GroupInfo, deviceID string, client *whatsmeow.Client) {
	// Only process events that have actual changes
	hasChanges := len(evt.Join) > 0 || len(evt.Leave) > 0 || len(evt.Promote) > 0 || len(evt.Demote) > 0 ||
		evt.Name != nil || evt.Topic != nil || evt.Locked != nil || evt.Announce != nil

	if !hasChanges {
		return
	}

	// Log group events for debugging
	if len(evt.Join) > 0 {
		log.Infof("Group %s: %d users joined at %s", evt.JID, len(evt.Join), evt.Timestamp)
	}
	if len(evt.Leave) > 0 {
		log.Infof("Group %s: %d users left at %s", evt.JID, len(evt.Leave), evt.Timestamp)
	}
	if len(evt.Promote) > 0 {
		log.Infof("Group %s: %d users promoted at %s", evt.JID, len(evt.Promote), evt.Timestamp)
	}
	if len(evt.Demote) > 0 {
		log.Infof("Group %s: %d users demoted at %s", evt.JID, len(evt.Demote), evt.Timestamp)
	}

	// Forward group info event to webhook if configured
	if len(config.WhatsappWebhook) > 0 {
		go func(e *events.GroupInfo, c *whatsmeow.Client) {
			webhookCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := forwardGroupInfoToWebhook(webhookCtx, e, deviceID, c); err != nil {
				logrus.Errorf("Failed to forward group info event to webhook: %v", err)
			}
		}(evt, client)
	}
}
