package whatsapp

import (
	"context"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type deleteLIDStore struct {
	store.LIDStore
}

func (deleteLIDStore) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	if lid.User == "456" {
		return types.JID{User: "123", Device: 5, Server: types.DefaultUserServer}, nil
	}
	return types.EmptyJID, nil
}

type deleteForMeRepoSpy struct {
	messageHandlerRepoSpy
	deleteCalls     int
	deletedByDevice []string
}

func (r *deleteForMeRepoSpy) DeleteMessage(_, _ string) error {
	r.deleteCalls++
	return nil
}

func (r *deleteForMeRepoSpy) DeleteMessageByDevice(deviceID, _, _ string) error {
	r.deletedByDevice = append(r.deletedByDevice, deviceID)
	return nil
}

func TestHandleDeleteForMeWithoutDeviceSkipsStorageAndWebhook(t *testing.T) {
	delivered := setupHandleMessageWebhookTest(t)
	evt := &events.DeleteForMe{MessageID: "shared-id", ChatJID: types.NewJID("123", types.DefaultUserServer)}
	repo := &deleteForMeRepoSpy{}
	repo.existingByID = map[string]*domainChatStorage.Message{
		evt.MessageID: {ChatJID: evt.ChatJID.String(), Content: "another device's private message"},
	}

	for _, deviceID := range []string{"", " \t "} {
		handleDeleteForMe(t.Context(), evt, repo, deviceID, nil)
	}
	mustDrainWebhooks(t)

	require.Zero(t, repo.getByIDCalls)
	require.Zero(t, repo.getByIDAndDeviceCalls)
	require.Zero(t, repo.deleteCalls)
	require.Empty(t, repo.deletedByDevice)
	require.Empty(t, delivered)
}

func TestHandleDeleteForMeResolvesDeviceFromContext(t *testing.T) {
	delivered := setupHandleMessageWebhookTest(t)
	const deviceID = "device-1"
	ctx := ContextWithDevice(t.Context(), NewDeviceInstance(deviceID, nil, nil))
	evt := &events.DeleteForMe{MessageID: "shared-id", ChatJID: types.NewJID("123", types.DefaultUserServer)}
	repo := &deleteForMeRepoSpy{}
	repo.existingByDeviceAndID = map[string]*domainChatStorage.Message{
		deviceID + "|" + evt.MessageID: {ChatJID: evt.ChatJID.String(), Content: "hello"},
	}

	handleDeleteForMe(ctx, evt, repo, "  ", nil)
	mustDrainWebhooks(t)

	require.Zero(t, repo.getByIDCalls)
	require.Equal(t, deviceID, repo.lastLookupDeviceID)
	require.Zero(t, repo.deleteCalls)
	require.Equal(t, []string{deviceID}, repo.deletedByDevice)
	require.Len(t, delivered, 1)
	require.Equal(t, deviceID, (<-delivered)["device_id"])
}

func TestHandleDeleteForMeForwardsMissingMessageToDeviceWebhook(t *testing.T) {
	delivered := setupHandleMessageWebhookTest(t)
	config.WhatsappWebhook = nil
	const deviceID = "789@s.whatsapp.net"
	previous := webhookStorageForTest
	t.Cleanup(func() { webhookStorageForTest = previous })
	webhookStorageForTest = func(jid string) (*domainChatStorage.DeviceRecord, error) {
		if jid != deviceID {
			return nil, nil
		}
		url := "https://example.test/device-webhook"
		return &domainChatStorage.DeviceRecord{WebhookURL: &url, WebhookEvents: "message.deleted"}, nil
	}

	client := &whatsmeow.Client{Store: &store.Device{LIDs: deleteLIDStore{}}}
	evt := &events.DeleteForMe{
		ChatJID: types.NewJID("456", "lid"), MessageID: "old-message", IsFromMe: true,
	}
	repo := &messageHandlerRepoSpy{}
	handleDeleteForMe(t.Context(), evt, repo, deviceID, client)
	mustDrainWebhooks(t)

	require.Equal(t, deviceID, repo.lastLookupDeviceID)
	require.Len(t, delivered, 1)
	body := <-delivered
	require.Equal(t, "message.deleted", body["event"])
	require.Equal(t, deviceID, body["device_id"])
	payload := body["payload"].(map[string]any)
	require.Equal(t, evt.MessageID, payload["deleted_message_id"])
	require.Equal(t, "123@s.whatsapp.net", payload["chat_id"])
	require.Equal(t, true, payload["was_from_me"])
	require.NotContains(t, payload, "original_content")
}

func TestCreateDeletePayloadNormalizesStoredLID(t *testing.T) {
	setupHandleMessageWebhookTest(t)
	client := &whatsmeow.Client{Store: &store.Device{LIDs: deleteLIDStore{}}}
	message := &domainChatStorage.Message{ChatJID: "456@lid", Content: "hello"}
	body, err := createDeletePayload(t.Context(), &events.DeleteForMe{}, message, "", client)
	require.NoError(t, err)
	payload := body["payload"].(map[string]any)
	require.Equal(t, "123@s.whatsapp.net", payload["chat_id"])
	require.Equal(t, message.Content, payload["original_content"])
}
