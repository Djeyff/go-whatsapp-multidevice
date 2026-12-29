package whatsapp

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

func TestHandleMessageReactionStoresReactionAndForwardsWebhook(t *testing.T) {
	originalWebhookURLs := config.WhatsappWebhook
	originalWebhookEvents := config.WhatsappWebhookEvents
	originalAutoReply := config.WhatsappAutoReplyMessage
	originalAutoMarkRead := config.WhatsappAutoMarkRead
	originalSubmit := submitWebhookFn
	originalLog := log
	defer func() {
		config.WhatsappWebhook = originalWebhookURLs
		config.WhatsappWebhookEvents = originalWebhookEvents
		config.WhatsappAutoReplyMessage = originalAutoReply
		config.WhatsappAutoMarkRead = originalAutoMarkRead
		submitWebhookFn = originalSubmit
		log = originalLog
	}()

	log = waLog.Noop
	config.WhatsappWebhook = []string{"https://example.test/webhook"}
	config.WhatsappWebhookEvents = nil
	config.WhatsappAutoReplyMessage = ""
	config.WhatsappAutoMarkRead = false

	repo := &messageHandlerRepoSpy{}
	done := make(chan map[string]any, 1)
	submitWebhookFn = func(_ context.Context, payload map[string]any, _ string, _ *domainChatStorage.DeviceWebhookConfig) error {
		done <- payload
		return nil
	}

	evt := reactionEventForTest("reaction-event-1", "msg-1", "\U0001f44d")
	handleMessage(context.Background(), evt, repo, nil)

	if got := repo.createReactionCount(); got != 1 {
		t.Fatalf("expected reaction path to call CreateReaction once, got %d", got)
	}
	if got := repo.createMessageCount(); got != 0 {
		t.Fatalf("expected reaction path not to call CreateMessage, got %d", got)
	}

	select {
	case payload := <-done:
		if got := payload["event"]; got != EventTypeMessageReaction {
			t.Fatalf("expected webhook event %q, got %v", EventTypeMessageReaction, got)
		}
		eventPayload, ok := payload["payload"].(map[string]any)
		if !ok {
			t.Fatalf("expected payload map, got %T", payload["payload"])
		}
		if got := eventPayload["reaction"]; got != "\U0001f44d" {
			t.Fatalf("expected reaction in webhook payload, got %v", got)
		}
		if got := eventPayload["reacted_message_id"]; got != "msg-1" {
			t.Fatalf("expected reacted message id, got %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for webhook submission")
	}
}

func TestHandleWebhookForwardSkipsBroadcastRegardlessOfChatwoot(t *testing.T) {
	originalWebhookURLs := config.WhatsappWebhook
	originalWebhookEvents := config.WhatsappWebhookEvents
	originalChatwootEnabled := config.ChatwootEnabled
	originalSubmit := submitWebhookFn
	originalLog := log
	defer func() {
		config.WhatsappWebhook = originalWebhookURLs
		config.WhatsappWebhookEvents = originalWebhookEvents
		config.ChatwootEnabled = originalChatwootEnabled
		submitWebhookFn = originalSubmit
		log = originalLog
	}()

	log = waLog.Noop
	config.WhatsappWebhook = []string{"https://example.test/webhook"}
	config.WhatsappWebhookEvents = nil

	delivered := make(chan map[string]any, 8)
	submitWebhookFn = func(_ context.Context, payload map[string]any, _ string, _ *domainChatStorage.DeviceWebhookConfig) error {
		delivered <- payload
		return nil
	}

	// Broadcast/status messages must never reach webhooks, whether Chatwoot is
	// enabled or not: the Chatwoot pipeline rejects status@broadcast anyway,
	// and plain webhook consumers must not start receiving broadcast noise
	// just because Chatwoot is turned on (regression from PR #671).
	statusChat := types.NewJID("status", types.BroadcastServer)
	for _, chatwootEnabled := range []bool{false, true} {
		config.ChatwootEnabled = chatwootEnabled
		handleWebhookForward(context.Background(), textEventForTest("broadcast-1", statusChat), nil)
	}

	// Control: a regular DM must still be forwarded, so the guard is proven
	// to filter broadcasts specifically rather than everything.
	config.ChatwootEnabled = false
	dmChat := types.NewJID("628123456789", types.DefaultUserServer)
	handleWebhookForward(context.Background(), textEventForTest("dm-1", dmChat), nil)

	select {
	case payload := <-delivered:
		eventPayload, ok := payload["payload"].(map[string]any)
		if !ok {
			t.Fatalf("expected payload map, got %T", payload["payload"])
		}
		if got := eventPayload["id"]; got != "dm-1" {
			t.Fatalf("expected control message dm-1 to be forwarded, got %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for control message webhook submission")
	}

	// Give any (buggy) broadcast forwarding goroutines time to land, then
	// assert nothing else was delivered.
	time.Sleep(200 * time.Millisecond)
	select {
	case payload := <-delivered:
		t.Fatalf("broadcast message was forwarded to webhook: %+v", payload)
	default:
	}
}

func textEventForTest(eventID string, chat types.JID) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     chat,
				Sender:   types.NewJID("628111111111", types.DefaultUserServer),
				IsFromMe: false,
			},
			ID:        eventID,
			Timestamp: time.Date(2026, time.May, 16, 8, 0, 0, 0, time.UTC),
		},
		Message: &waE2E.Message{
			Conversation: protoString("hello"),
		},
	}
}

type messageHandlerRepoSpy struct {
	domainChatStorage.IChatStorageRepository
	mu                    sync.Mutex
	createMessageCalls    int
	createReactionCalls   int
	getByIDCalls          int
	getByIDAndDeviceCalls int
	lastLookupDeviceID    string
	lastLookupMessageID   string
	lookupBeforeCreate    bool
	existingByID          map[string]*domainChatStorage.Message
	existingByDeviceAndID map[string]*domainChatStorage.Message
	lookupErr             error
	storeOnCreate         bool
}

func (r *messageHandlerRepoSpy) GetMessageByID(id string) (*domainChatStorage.Message, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.getByIDCalls++
	r.lastLookupDeviceID = ""
	r.lastLookupMessageID = id
	if r.createMessageCalls == 0 {
		r.lookupBeforeCreate = true
	}
	if r.lookupErr != nil {
		return nil, r.lookupErr
	}
	if r.existingByID != nil {
		return r.existingByID[id], nil
	}
	return nil, nil
}

func (r *messageHandlerRepoSpy) GetMessageByIDAndDevice(deviceID, id string) (*domainChatStorage.Message, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.getByIDAndDeviceCalls++
	r.lastLookupDeviceID = deviceID
	r.lastLookupMessageID = id
	if r.createMessageCalls == 0 {
		r.lookupBeforeCreate = true
	}
	if r.lookupErr != nil {
		return nil, r.lookupErr
	}
	if r.existingByDeviceAndID != nil {
		if msg, ok := r.existingByDeviceAndID[deviceID+"|"+id]; ok {
			return msg, nil
		}
	}
	if r.existingByID != nil {
		return r.existingByID[id], nil
	}
	return nil, nil
}

func (r *messageHandlerRepoSpy) CreateMessage(ctx context.Context, evt *events.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.createMessageCalls++
	if r.storeOnCreate && evt != nil {
		stored := &domainChatStorage.Message{
			ID:      evt.Info.ID,
			Content: "stored",
		}
		if r.existingByID == nil {
			r.existingByID = make(map[string]*domainChatStorage.Message)
		}
		r.existingByID[evt.Info.ID] = stored
		if inst, ok := DeviceFromContext(ctx); ok && inst != nil {
			deviceID := inst.JID()
			if deviceID == "" {
				deviceID = inst.ID()
			}
			if deviceID != "" {
				if r.existingByDeviceAndID == nil {
					r.existingByDeviceAndID = make(map[string]*domainChatStorage.Message)
				}
				r.existingByDeviceAndID[deviceID+"|"+evt.Info.ID] = stored
			}
		}
	}
	return nil
}

func (r *messageHandlerRepoSpy) CreateReaction(context.Context, *events.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.createReactionCalls++
	return nil
}

func (r *messageHandlerRepoSpy) createMessageCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.createMessageCalls
}

func (r *messageHandlerRepoSpy) createReactionCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.createReactionCalls
}

func setupHandleMessageWebhookTest(t *testing.T) chan map[string]any {
	t.Helper()

	originalWebhookURLs := config.WhatsappWebhook
	originalWebhookEvents := config.WhatsappWebhookEvents
	originalAutoReply := config.WhatsappAutoReplyMessage
	originalAutoMarkRead := config.WhatsappAutoMarkRead
	originalAutoDownload := config.WhatsappAutoDownloadMedia
	originalChatwootEnabled := config.ChatwootEnabled
	originalSubmit := submitWebhookFn
	originalLog := log

	t.Cleanup(func() {
		drainCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = DrainPendingWebhooks(drainCtx)
		cancel()
		config.WhatsappWebhook = originalWebhookURLs
		config.WhatsappWebhookEvents = originalWebhookEvents
		config.WhatsappAutoReplyMessage = originalAutoReply
		config.WhatsappAutoMarkRead = originalAutoMarkRead
		config.WhatsappAutoDownloadMedia = originalAutoDownload
		config.ChatwootEnabled = originalChatwootEnabled
		submitWebhookFn = originalSubmit
		log = originalLog
	})

	t.Setenv("RETENA_WEBHOOK_SUPPRESS_DUPLICATE_REPLAY", "")
	log = waLog.Noop
	config.WhatsappWebhook = []string{"https://example.test/webhook"}
	config.WhatsappWebhookEvents = nil
	config.WhatsappAutoReplyMessage = ""
	config.WhatsappAutoMarkRead = false
	config.WhatsappAutoDownloadMedia = false
	config.ChatwootEnabled = false

	delivered := make(chan map[string]any, 16)
	submitWebhookFn = func(_ context.Context, payload map[string]any, _ string, _ *domainChatStorage.DeviceWebhookConfig) error {
		delivered <- payload
		return nil
	}
	return delivered
}

func mustDrainWebhooks(t *testing.T) {
	t.Helper()
	drainCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := DrainPendingWebhooks(drainCtx); err != nil {
		t.Fatalf("DrainPendingWebhooks failed: %v", err)
	}
}

func TestHandleMessageBrandNewForwardsNormally(t *testing.T) {
	delivered := setupHandleMessageWebhookTest(t)

	repo := &messageHandlerRepoSpy{storeOnCreate: true}
	ctx := ContextWithDevice(context.Background(), NewDeviceInstance("dev-1", nil, repo))
	dmChat := types.NewJID("628123456789", types.DefaultUserServer)

	handleMessage(ctx, textEventForTest("msg-brand-new-1", dmChat), repo, nil)
	mustDrainWebhooks(t)

	if got := repo.createMessageCount(); got != 1 {
		t.Fatalf("expected CreateMessage once, got %d", got)
	}
	repo.mu.Lock()
	byDeviceCalls := repo.getByIDAndDeviceCalls
	lastDevice := repo.lastLookupDeviceID
	lastMsgID := repo.lastLookupMessageID
	beforeCreate := repo.lookupBeforeCreate
	repo.mu.Unlock()

	if byDeviceCalls != 1 || lastDevice != "dev-1" || lastMsgID != "msg-brand-new-1" {
		t.Fatalf("expected GetMessageByIDAndDevice(dev-1, msg-brand-new-1), got calls=%d device=%q id=%q", byDeviceCalls, lastDevice, lastMsgID)
	}
	if !beforeCreate {
		t.Fatal("expected duplicate lookup to happen before CreateMessage")
	}

	select {
	case payload := <-delivered:
		if got := payload["event"]; got != EventTypeMessage {
			t.Fatalf("expected event %q, got %v", EventTypeMessage, got)
		}
		eventPayload, ok := payload["payload"].(map[string]any)
		if !ok {
			t.Fatalf("expected payload map, got %T", payload["payload"])
		}
		if got := eventPayload["id"]; got != "msg-brand-new-1" {
			t.Fatalf("expected forwarded message id msg-brand-new-1, got %v", got)
		}
	default:
		t.Fatal("expected brand-new message to be forwarded to webhook")
	}
}

func TestHandleMessageAlreadyStoredSuppressesDuplicateReplay(t *testing.T) {
	dmChat := types.NewJID("628123456789", types.DefaultUserServer)

	cases := []struct {
		name     string
		deviceID string
		existing *domainChatStorage.Message
	}{
		{
			name:     "stored text content with device scope",
			deviceID: "dev-1",
			existing: &domainChatStorage.Message{ID: "dup-text-1", Content: "already seen"},
		},
		{
			name:     "stored media type",
			deviceID: "dev-1",
			existing: &domainChatStorage.Message{ID: "dup-media-1", MediaType: "audio"},
		},
		{
			name:     "stored media url with empty device fallback to GetMessageByID",
			deviceID: "",
			existing: &domainChatStorage.Message{ID: "dup-url-1", URL: "https://mmg.whatsapp.net/file.enc"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			delivered := setupHandleMessageWebhookTest(t)

			repo := &messageHandlerRepoSpy{
				existingByID: map[string]*domainChatStorage.Message{
					tc.existing.ID: tc.existing,
				},
			}
			ctx := context.Background()
			if tc.deviceID != "" {
				repo.existingByDeviceAndID = map[string]*domainChatStorage.Message{
					tc.deviceID + "|" + tc.existing.ID: tc.existing,
				}
				ctx = ContextWithDevice(ctx, NewDeviceInstance(tc.deviceID, nil, repo))
			}

			handleMessage(ctx, textEventForTest(tc.existing.ID, dmChat), repo, nil)
			mustDrainWebhooks(t)

			if got := repo.createMessageCount(); got != 1 {
				t.Fatalf("expected CreateMessage to still run for DB consistency, got %d", got)
			}
			select {
			case payload := <-delivered:
				t.Fatalf("expected duplicate replay to suppress webhook, but forwarded: %+v", payload)
			default:
			}
		})
	}

	t.Run("kill switch false disables suppression", func(t *testing.T) {
		delivered := setupHandleMessageWebhookTest(t)
		t.Setenv("RETENA_WEBHOOK_SUPPRESS_DUPLICATE_REPLAY", "false")

		repo := &messageHandlerRepoSpy{
			existingByID: map[string]*domainChatStorage.Message{
				"dup-killswitch-1": {ID: "dup-killswitch-1", Content: "already seen"},
			},
		}

		handleMessage(context.Background(), textEventForTest("dup-killswitch-1", dmChat), repo, nil)
		mustDrainWebhooks(t)

		select {
		case payload := <-delivered:
			eventPayload, _ := payload["payload"].(map[string]any)
			if got := eventPayload["id"]; got != "dup-killswitch-1" {
				t.Fatalf("expected dup-killswitch-1 to forward when kill switch is false, got %v", got)
			}
		default:
			t.Fatal("expected duplicate message to forward when RETENA_WEBHOOK_SUPPRESS_DUPLICATE_REPLAY=false")
		}
	})
}

func TestHandleMessageEmptyPlaceholderUpgradeStillForwards(t *testing.T) {
	dmChat := types.NewJID("628123456789", types.DefaultUserServer)

	t.Run("placeholder upgraded with audio", func(t *testing.T) {
		delivered := setupHandleMessageWebhookTest(t)
		repo := &messageHandlerRepoSpy{
			existingByDeviceAndID: map[string]*domainChatStorage.Message{
				"dev-1|placeholder-audio-1": {
					ID:        "placeholder-audio-1",
					Content:   "   ",
					MediaType: "",
					URL:       "",
				},
			},
		}
		ctx := ContextWithDevice(context.Background(), NewDeviceInstance("dev-1", nil, repo))
		audioEvt := &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{
					Chat:     dmChat,
					Sender:   types.NewJID("628111111111", types.DefaultUserServer),
					IsFromMe: false,
				},
				ID:        "placeholder-audio-1",
				Timestamp: time.Date(2026, time.May, 16, 8, 2, 0, 0, time.UTC),
			},
			Message: &waE2E.Message{
				AudioMessage: &waE2E.AudioMessage{
					URL:      protoString("https://mmg.whatsapp.net/audio.enc"),
					Mimetype: protoString("audio/ogg; codecs=opus"),
					Seconds:  protoUint32(12),
					PTT:      protoBool(true),
				},
			},
		}

		handleMessage(ctx, audioEvt, repo, nil)
		mustDrainWebhooks(t)

		select {
		case payload := <-delivered:
			eventPayload, _ := payload["payload"].(map[string]any)
			if got := eventPayload["id"]; got != "placeholder-audio-1" {
				t.Fatalf("expected placeholder-audio-1 to forward, got %v", got)
			}
			if _, ok := eventPayload["audio"]; !ok {
				t.Fatalf("expected audio field in upgraded webhook payload, got %+v", eventPayload)
			}
		default:
			t.Fatal("expected empty placeholder upgraded with audio to still forward")
		}
	})

	t.Run("placeholder upgraded with text", func(t *testing.T) {
		delivered := setupHandleMessageWebhookTest(t)
		repo := &messageHandlerRepoSpy{
			existingByID: map[string]*domainChatStorage.Message{
				"placeholder-text-1": {
					ID:        "placeholder-text-1",
					Content:   "",
					MediaType: "",
					URL:       "",
				},
			},
		}

		handleMessage(context.Background(), textEventForTest("placeholder-text-1", dmChat), repo, nil)
		mustDrainWebhooks(t)

		select {
		case payload := <-delivered:
			eventPayload, _ := payload["payload"].(map[string]any)
			if got := eventPayload["id"]; got != "placeholder-text-1" {
				t.Fatalf("expected placeholder-text-1 to forward, got %v", got)
			}
			if got := eventPayload["body"]; got != "hello" {
				t.Fatalf("expected upgraded text body 'hello', got %v", got)
			}
		default:
			t.Fatal("expected empty placeholder upgraded with text to still forward")
		}
	})
}

func TestHandleMessageEditsRevokesReactionsSecretAndEmptyIDAlwaysForward(t *testing.T) {
	dmChat := types.NewJID("628123456789", types.DefaultUserServer)

	t.Run("MESSAGE_EDIT always forwards even if id exists", func(t *testing.T) {
		delivered := setupHandleMessageWebhookTest(t)
		repo := &messageHandlerRepoSpy{
			existingByID: map[string]*domainChatStorage.Message{
				"edit-evt-1": {ID: "edit-evt-1", Content: "existing"},
				"orig-msg-1": {ID: "orig-msg-1", Content: "original"},
			},
		}
		editEvt := &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{
					Chat:     dmChat,
					Sender:   types.NewJID("628111111111", types.DefaultUserServer),
					IsFromMe: false,
				},
				ID:        "edit-evt-1",
				Timestamp: time.Date(2026, time.May, 16, 8, 5, 0, 0, time.UTC),
			},
			Message: &waE2E.Message{
				ProtocolMessage: &waE2E.ProtocolMessage{
					Type: protoProtocolMessageType(waE2E.ProtocolMessage_MESSAGE_EDIT),
					Key: &waCommon.MessageKey{
						RemoteJID: protoString("628123456789@s.whatsapp.net"),
						FromMe:    protoBool(false),
						ID:        protoString("orig-msg-1"),
					},
					EditedMessage: &waE2E.Message{
						Conversation: protoString("edited body"),
					},
				},
			},
		}

		handleMessage(context.Background(), editEvt, repo, nil)
		mustDrainWebhooks(t)

		select {
		case payload := <-delivered:
			if got := payload["event"]; got != EventTypeMessageEdited {
				t.Fatalf("expected %q, got %v", EventTypeMessageEdited, got)
			}
		default:
			t.Fatal("expected MESSAGE_EDIT to always forward")
		}
	})

	t.Run("REVOKE always forwards even if id exists", func(t *testing.T) {
		delivered := setupHandleMessageWebhookTest(t)
		repo := &messageHandlerRepoSpy{
			existingByID: map[string]*domainChatStorage.Message{
				"revoke-evt-1": {ID: "revoke-evt-1", Content: "existing"},
				"orig-msg-1":   {ID: "orig-msg-1", Content: "original"},
			},
		}
		revokeEvt := &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{
					Chat:     dmChat,
					Sender:   types.NewJID("628111111111", types.DefaultUserServer),
					IsFromMe: false,
				},
				ID:        "revoke-evt-1",
				Timestamp: time.Date(2026, time.May, 16, 8, 6, 0, 0, time.UTC),
			},
			Message: &waE2E.Message{
				ProtocolMessage: &waE2E.ProtocolMessage{
					Type: protoProtocolMessageType(waE2E.ProtocolMessage_REVOKE),
					Key: &waCommon.MessageKey{
						RemoteJID: protoString("628123456789@s.whatsapp.net"),
						FromMe:    protoBool(false),
						ID:        protoString("orig-msg-1"),
					},
				},
			},
		}

		handleMessage(context.Background(), revokeEvt, repo, nil)
		mustDrainWebhooks(t)

		select {
		case payload := <-delivered:
			if got := payload["event"]; got != EventTypeMessageRevoked {
				t.Fatalf("expected %q, got %v", EventTypeMessageRevoked, got)
			}
		default:
			t.Fatal("expected REVOKE to always forward")
		}
	})

	t.Run("reaction always forwards even if id exists", func(t *testing.T) {
		delivered := setupHandleMessageWebhookTest(t)
		repo := &messageHandlerRepoSpy{
			existingByID: map[string]*domainChatStorage.Message{
				"react-evt-1": {ID: "react-evt-1", Content: "existing"},
				"orig-msg-1":  {ID: "orig-msg-1", Content: "original"},
			},
		}

		handleMessage(context.Background(), reactionEventForTest("react-evt-1", "orig-msg-1", "\U0001f525"), repo, nil)
		mustDrainWebhooks(t)

		select {
		case payload := <-delivered:
			if got := payload["event"]; got != EventTypeMessageReaction {
				t.Fatalf("expected %q, got %v", EventTypeMessageReaction, got)
			}
		default:
			t.Fatal("expected reaction to always forward")
		}
	})

	t.Run("SecretEncryptedMessage never suppressed", func(t *testing.T) {
		delivered := setupHandleMessageWebhookTest(t)
		repo := &messageHandlerRepoSpy{
			existingByID: map[string]*domainChatStorage.Message{
				"secret-evt-1": {ID: "secret-evt-1", Content: "existing"},
			},
		}
		secretEvt := &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{
					Chat:     dmChat,
					Sender:   types.NewJID("628111111111", types.DefaultUserServer),
					IsFromMe: false,
				},
				ID:        "secret-evt-1",
				Timestamp: time.Date(2026, time.May, 16, 8, 7, 0, 0, time.UTC),
			},
			Message: &waE2E.Message{
				SecretEncryptedMessage: &waE2E.SecretEncryptedMessage{},
			},
		}

		handleMessage(context.Background(), secretEvt, repo, nil)
		mustDrainWebhooks(t)

		select {
		case payload := <-delivered:
			eventPayload, _ := payload["payload"].(map[string]any)
			if got := eventPayload["id"]; got != "secret-evt-1" {
				t.Fatalf("expected secret-evt-1 to forward, got %v", got)
			}
		default:
			t.Fatal("expected SecretEncryptedMessage to never be suppressed")
		}
	})

	t.Run("empty message ID never suppressed", func(t *testing.T) {
		delivered := setupHandleMessageWebhookTest(t)
		repo := &messageHandlerRepoSpy{
			existingByID: map[string]*domainChatStorage.Message{
				"": {ID: "", Content: "existing"},
			},
		}

		handleMessage(context.Background(), textEventForTest("", dmChat), repo, nil)
		mustDrainWebhooks(t)

		select {
		case <-delivered:
		default:
			t.Fatal("expected message with empty ID to never be suppressed")
		}
	})
}

func TestHandleMessageSQLiteLookupErrorFailsOpenAndForwards(t *testing.T) {
	delivered := setupHandleMessageWebhookTest(t)
	dmChat := types.NewJID("628123456789", types.DefaultUserServer)

	repo := &messageHandlerRepoSpy{
		lookupErr: errors.New("database is locked"),
	}
	ctx := ContextWithDevice(context.Background(), NewDeviceInstance("dev-1", nil, repo))

	handleMessage(ctx, textEventForTest("msg-lookup-err-1", dmChat), repo, nil)
	mustDrainWebhooks(t)

	select {
	case payload := <-delivered:
		eventPayload, _ := payload["payload"].(map[string]any)
		if got := eventPayload["id"]; got != "msg-lookup-err-1" {
			t.Fatalf("expected msg-lookup-err-1 to forward on lookup error, got %v", got)
		}
	default:
		t.Fatal("expected lookup error to fail open and forward webhook")
	}
}

func TestDrainPendingWebhooksWaitsForSlowWebhookAndRespectsTimeout(t *testing.T) {
	setupHandleMessageWebhookTest(t)
	dmChat := types.NewJID("628123456789", types.DefaultUserServer)

	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseSlowWebhook := func() {
		releaseOnce.Do(func() {
			close(release)
		})
	}
	defer releaseSlowWebhook()
	var completed atomic.Bool

	submitWebhookFn = func(_ context.Context, _ map[string]any, _ string, _ *domainChatStorage.DeviceWebhookConfig) error {
		close(started)
		<-release
		completed.Store(true)
		return nil
	}

	handleWebhookForward(context.Background(), textEventForTest("msg-slow-1", dmChat), nil)

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow webhook goroutine to start")
	}

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()
	if err := DrainPendingWebhooks(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded while webhook is still running, got %v", err)
	}
	if completed.Load() {
		t.Fatal("expected webhook to still be blocked while release channel is open")
	}

	drainErrCh := make(chan error, 1)
	go func() {
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer waitCancel()
		drainErrCh <- DrainPendingWebhooks(waitCtx)
	}()

	select {
	case err := <-drainErrCh:
		t.Fatalf("DrainPendingWebhooks returned prematurely before slow webhook finished: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	releaseSlowWebhook()

	select {
	case err := <-drainErrCh:
		if err != nil {
			t.Fatalf("expected clean DrainPendingWebhooks after release, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DrainPendingWebhooks to return after release")
	}

	if !completed.Load() {
		t.Fatal("expected slow webhook to have completed before DrainPendingWebhooks returned")
	}

	if err := DrainPendingWebhooks(context.Background()); err != nil {
		t.Fatalf("expected DrainPendingWebhooks to return nil when idle, got %v", err)
	}
}

func TestDuplicateReplaySuppressLogLimiterRateLimitsPer60Seconds(t *testing.T) {
	var limiter duplicateReplaySuppressLogLimiter
	base := time.Date(2026, time.December, 29, 12, 0, 0, 0, time.UTC)

	if shouldLog, count := limiter.record(base); !shouldLog || count != 1 {
		t.Fatalf("first event = (%v, %d), want (true, 1)", shouldLog, count)
	}
	if shouldLog, count := limiter.record(base.Add(10 * time.Second)); shouldLog || count != 0 {
		t.Fatalf("event at +10s = (%v, %d), want (false, 0)", shouldLog, count)
	}
	if shouldLog, count := limiter.record(base.Add(59 * time.Second)); shouldLog || count != 0 {
		t.Fatalf("event at +59s = (%v, %d), want (false, 0)", shouldLog, count)
	}
	if shouldLog, count := limiter.record(base.Add(60 * time.Second)); !shouldLog || count != 3 {
		t.Fatalf("event at +60s = (%v, %d), want (true, 3)", shouldLog, count)
	}
}

func reactionEventForTest(eventID, targetID, emoji string) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     types.NewJID("628123456789", types.DefaultUserServer),
				Sender:   types.NewJID("628111111111", types.DefaultUserServer),
				IsFromMe: false,
			},
			ID:        eventID,
			Timestamp: time.Date(2026, time.May, 16, 8, 0, 0, 0, time.UTC),
		},
		Message: &waE2E.Message{
			ReactionMessage: &waE2E.ReactionMessage{
				Key: &waCommon.MessageKey{
					RemoteJID: protoString("628123456789@s.whatsapp.net"),
					FromMe:    protoBool(false),
					ID:        protoString(targetID),
				},
				Text: protoString(emoji),
			},
		},
	}
}
