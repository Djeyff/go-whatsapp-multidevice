package chatstorage

import (
	"testing"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
)

// TestSQLiteRepositoryWebhookConfigOverrideSetAndClear proves the route's two
// write shapes against a real sqlite row: setting a per-device secret and
// clearing it so signing falls back to the env secret (webhook.go:48-50).
func TestSQLiteRepositoryWebhookConfigOverrideSetAndClear(t *testing.T) {
	repo := newTestSQLiteRepository(t)

	if err := repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{
		DeviceID:    "session-a",
		DisplayName: "Session A",
		JID:         "628123456789@s.whatsapp.net",
	}); err != nil {
		t.Fatalf("save device record: %v", err)
	}

	webhookURL := "https://hook.example.com"
	if err := repo.SetDeviceWebhookConfig("session-a", &domainChatStorage.DeviceWebhookConfig{
		WebhookURL:    &webhookURL,
		WebhookSecret: "rotated-override",
		WebhookEvents: "message",
	}); err != nil {
		t.Fatalf("set override: %v", err)
	}

	config, err := repo.GetDeviceWebhookConfig("session-a")
	if err != nil {
		t.Fatalf("get config after set: %v", err)
	}
	if config == nil || config.WebhookSecret != "rotated-override" {
		t.Fatalf("expected override to persist, got %+v", config)
	}

	// Clearing the override (secret "") is what the PUT route does when the
	// secret is omitted/empty: the env secret becomes effective again.
	if err := repo.SetDeviceWebhookConfig("session-a", &domainChatStorage.DeviceWebhookConfig{
		WebhookURL:    &webhookURL,
		WebhookSecret: "",
		WebhookEvents: "message",
	}); err != nil {
		t.Fatalf("clear override: %v", err)
	}

	config, err = repo.GetDeviceWebhookConfig("session-a")
	if err != nil {
		t.Fatalf("get config after clear: %v", err)
	}
	if config == nil {
		t.Fatal("expected config row after clear, got nil")
	}
	if config.WebhookSecret != "" {
		t.Fatalf("expected cleared override, got %q", config.WebhookSecret)
	}

	record, err := repo.GetDeviceRecordByJID("628123456789@s.whatsapp.net")
	if err != nil {
		t.Fatalf("get device record: %v", err)
	}
	if record == nil || record.WebhookSecret != "" {
		t.Fatalf("expected cleared webhook_secret on device row, got %+v", record)
	}
}
