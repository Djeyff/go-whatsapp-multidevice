package whatsapp

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/sirupsen/logrus"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const duplicateReplaySuppressLogInterval = 60 * time.Second

type duplicateReplaySuppressLogLimiter struct {
	mu              sync.Mutex
	lastLoggedAt    time.Time
	suppressedSince uint64
}

var duplicateReplaySuppressLog duplicateReplaySuppressLogLimiter

func (l *duplicateReplaySuppressLogLimiter) record(now time.Time) (bool, uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.suppressedSince++
	if l.lastLoggedAt.IsZero() || now.Sub(l.lastLoggedAt) >= duplicateReplaySuppressLogInterval {
		count := l.suppressedSince
		l.suppressedSince = 0
		l.lastLoggedAt = now
		return true, count
	}
	return false, 0
}

func isDuplicateReplayWebhookSuppressionEnabled() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("RETENA_WEBHOOK_SUPPRESS_DUPLICATE_REPLAY")), "false")
}

func isPlainMessageForDuplicateSuppression(evt *events.Message) bool {
	if evt == nil || evt.Message == nil || strings.TrimSpace(evt.Info.ID) == "" {
		return false
	}
	if evt.Message.GetReactionMessage() != nil ||
		evt.Message.GetSecretEncryptedMessage() != nil ||
		evt.Message.GetProtocolMessage() != nil {
		return false
	}
	msg := utils.UnwrapMessage(evt.Message)
	if msg == nil {
		return false
	}
	if msg.GetReactionMessage() != nil ||
		msg.GetSecretEncryptedMessage() != nil ||
		msg.GetProtocolMessage() != nil {
		return false
	}
	return true
}

func resolveMessageDeviceID(ctx context.Context, client *whatsmeow.Client) string {
	deviceID := ""
	if inst, ok := DeviceFromContext(ctx); ok && inst != nil {
		deviceID = strings.TrimSpace(inst.JID())
		if deviceID == "" {
			deviceID = strings.TrimSpace(inst.ID())
		}
	}
	if deviceID == "" && client != nil && client.Store != nil && client.Store.ID != nil {
		deviceID = client.Store.ID.ToNonAD().String()
	}
	return deviceID
}

func hasStoredMessagePayload(existing *domainChatStorage.Message) bool {
	if existing == nil {
		return false
	}
	return strings.TrimSpace(existing.Content) != "" ||
		strings.TrimSpace(existing.MediaType) != "" ||
		strings.TrimSpace(existing.URL) != ""
}

func shouldSuppressDuplicateReplayWebhook(ctx context.Context, evt *events.Message, chatStorageRepo domainChatStorage.IChatStorageRepository, client *whatsmeow.Client) bool {
	if !isDuplicateReplayWebhookSuppressionEnabled() {
		return false
	}
	if !isPlainMessageForDuplicateSuppression(evt) {
		return false
	}
	if chatStorageRepo == nil {
		return false
	}

	var (
		existing *domainChatStorage.Message
		err      error
	)
	deviceID := resolveMessageDeviceID(ctx, client)
	if deviceID != "" {
		existing, err = chatStorageRepo.GetMessageByIDAndDevice(deviceID, evt.Info.ID)
	} else {
		existing, err = chatStorageRepo.GetMessageByID(evt.Info.ID)
	}
	if err != nil {
		logrus.WithFields(logrus.Fields{
			"event":       "webhook_duplicate_lookup_failed",
			"outcome":     "fail_open",
			"message_ref": safeLogRef("message", string(evt.Info.ID)),
			"error_class": safeErrorClass(err),
		}).Warn("Duplicate replay lookup failed; failing open to forward webhook")
		return false
	}
	return hasStoredMessagePayload(existing)
}

func logDuplicateReplayWebhookSuppressed(client *whatsmeow.Client, evt *events.Message) {
	shouldLog, count := duplicateReplaySuppressLog.record(time.Now())
	if !shouldLog {
		return
	}
	deviceRef := safeLogRef("device", "missing")
	if client != nil && client.Store != nil && client.Store.ID != nil {
		deviceRef = safeLogRef("device", client.Store.ID.ToNonAD().String())
	}
	messageRef := safeLogRef("message", "missing")
	if evt != nil {
		messageRef = safeLogRef("message", string(evt.Info.ID))
	}
	logrus.WithFields(logrus.Fields{
		"event":            "webhook_duplicate_suppressed",
		"suppressed_count": count,
		"window_seconds":   int(duplicateReplaySuppressLogInterval.Seconds()),
		"device_ref":       deviceRef,
		"message_ref":      messageRef,
	}).Info("Suppressed duplicate replay webhook forward")
}

func handleMessage(ctx context.Context, evt *events.Message, chatStorageRepo domainChatStorage.IChatStorageRepository, client *whatsmeow.Client) {
	logReceivedMessage(client, evt)

	// Materialize SecretEncryptedMessage{MESSAGE_EDIT} envelope (sent by recent
	// LID-migrated WhatsApp clients) into the legacy ProtocolMessage{MESSAGE_EDIT}
	// form, so chat storage, webhook, and auto-reply all use the existing
	// edit-handling paths unchanged. No-op when the envelope is absent or when
	// decryption fails.
	evt = materializeSecretEditMessage(ctx, evt, client)

	if isReactionMessage(evt) {
		if err := chatStorageRepo.CreateReaction(ctx, evt); err != nil {
			logrus.WithFields(logrus.Fields{
				"event": "reaction_store", "outcome": "failed",
				"message_ref": safeLogRef("message", string(evt.Info.ID)), "error_class": safeErrorClass(err),
			}).Warn("Incoming reaction storage failed")
		}

		handleWebhookForward(ctx, evt, client)
		return
	}

	suppressWebhook := shouldSuppressDuplicateReplayWebhook(ctx, evt, chatStorageRepo, client)

	if err := chatStorageRepo.CreateMessage(ctx, evt); err != nil {
		logrus.WithFields(logrus.Fields{
			"event": "message_store", "outcome": "failed",
			"message_ref": safeLogRef("message", string(evt.Info.ID)), "error_class": safeErrorClass(err),
		}).Warn("Incoming message storage failed")
	}

	// Handle image message if present
	handleImageMessage(ctx, evt, client)

	// Auto-mark message as read if configured
	handleAutoMarkRead(ctx, evt, client)

	// Handle auto-reply if configured
	handleAutoReply(ctx, evt, chatStorageRepo, client)

	// Forward to webhook if configured
	if suppressWebhook {
		logDuplicateReplayWebhookSuppressed(client, evt)
		return
	}
	handleWebhookForward(ctx, evt, client)
}

func handleImageMessage(ctx context.Context, evt *events.Message, client *whatsmeow.Client) {
	if !config.WhatsappAutoDownloadMedia {
		return
	}
	if client == nil {
		return
	}
	if img := evt.Message.GetImageMessage(); img != nil {
		if extracted, err := utils.ExtractMedia(ctx, client, config.PathStorages, img); err != nil {
			logrus.WithFields(logrus.Fields{
				"event": "image_download", "outcome": "failed", "error_class": safeErrorClass(err),
			}).Warn("Image download failed")
		} else {
			logrus.WithFields(logrus.Fields{
				"event": "image_download", "outcome": "stored", "media_ref": safeLogRef("media-path", extracted.MediaPath),
			}).Info("Image downloaded")
		}
	}
}

func handleAutoMarkRead(ctx context.Context, evt *events.Message, client *whatsmeow.Client) {
	// Only mark read if auto-mark read is enabled and message is incoming
	if !config.WhatsappAutoMarkRead || evt.Info.IsFromMe {
		return
	}

	if client == nil {
		return
	}

	// Mark the message as read
	messageIDs := []types.MessageID{evt.Info.ID}
	timestamp := time.Now()
	chat := evt.Info.Chat
	sender := evt.Info.Sender

	if err := client.MarkRead(ctx, messageIDs, timestamp, chat, sender); err != nil {
		logrus.WithFields(logrus.Fields{
			"event": "message_mark_read", "outcome": "failed",
			"message_ref": safeLogRef("message", string(evt.Info.ID)), "error_class": safeErrorClass(err),
		}).Warn("Message mark-read failed")
	} else {
		logrus.WithFields(logrus.Fields{
			"event": "message_mark_read", "outcome": "completed",
			"message_ref": safeLogRef("message", string(evt.Info.ID)),
		}).Debug("Message marked read")
	}
}

// materializeSecretEditMessage decrypts a SecretEncryptedMessage{MESSAGE_EDIT}
// envelope into its inner ProtocolMessage{MESSAGE_EDIT} form so downstream
// consumers (chat storage, webhook payload builder, auto-reply) can rely on
// the legacy edit-handling code paths unchanged. Returns the original event
// when no envelope is present, when the client is nil, or when decryption
// fails — preserving existing behavior in every other case.
func materializeSecretEditMessage(ctx context.Context, evt *events.Message, client *whatsmeow.Client) *events.Message {
	if evt == nil || evt.Message == nil || client == nil {
		return evt
	}
	msg := utils.UnwrapMessage(evt.Message)
	sem := msg.GetSecretEncryptedMessage()
	if sem == nil || sem.GetSecretEncType() != waE2E.SecretEncryptedMessage_MESSAGE_EDIT {
		return evt
	}
	decrypted, err := client.DecryptSecretEncryptedMessage(ctx, evt)
	if err != nil {
		targetID := ""
		if k := sem.GetTargetMessageKey(); k != nil {
			targetID = k.GetID()
		}
		logrus.WithFields(logrus.Fields{
			"event": "secret_edit_decrypt", "outcome": "failed",
			"message_ref": safeLogRef("message", string(evt.Info.ID)),
			"target_ref":  safeLogRef("message", targetID), "error_class": safeErrorClass(err),
		}).Warn("Secret edit decrypt failed")
		return evt
	}
	if decrypted == nil {
		return evt
	}
	cloned := *evt
	cloned.Message = decrypted
	return &cloned
}

func handleWebhookForward(ctx context.Context, evt *events.Message, client *whatsmeow.Client) {
	// Skip webhook for protocol messages that are internal sync messages
	if protocolMessage := evt.Message.GetProtocolMessage(); protocolMessage != nil {
		protocolType := protocolMessage.GetType().String()
		// Only allow REVOKE and MESSAGE_EDIT through - skip all other protocol messages
		// (HISTORY_SYNC_NOTIFICATION, APP_STATE_SYNC_KEY_SHARE, EPHEMERAL_SYNC_RESPONSE, etc.)
		switch protocolType {
		case "REVOKE", "MESSAGE_EDIT":
			// These are meaningful user actions, allow webhook
		default:
			log.Debugf("Skipping webhook for protocol message type: %s", protocolType)
			return
		}
	}

	// Broadcast/status messages are never forwarded, regardless of Chatwoot:
	// the Chatwoot pipeline rejects status@broadcast (a relayed status post
	// would only spawn a noise "Status" contact), and plain webhook consumers
	// must not receive broadcast noise just because Chatwoot is enabled.
	if strings.Contains(evt.Info.SourceString(), "broadcast") {
		return
	}

	// Forward to webhook if any webhook is configured (global or per-device)
	// The forwardPayloadToConfiguredWebhooks function itself handles the no-op case
	e, c := evt, client
	dispatchWebhookAsync(func() {
		webhookCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := forwardMessageToWebhook(webhookCtx, c, e); err != nil {
			logrus.WithFields(logrus.Fields{
				"event": "webhook_forward", "outcome": "failed", "error_class": safeErrorClass(err),
			}).Error("Webhook forward failed")
		}
	})
}
