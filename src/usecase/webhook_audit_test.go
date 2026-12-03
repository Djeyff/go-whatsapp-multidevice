package usecase

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/sirupsen/logrus"
)

// captureAuditLog redirects the global logrus output to a JSON buffer for one
// test and restores the previous configuration on cleanup.
func captureAuditLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previousOut := logrus.StandardLogger().Out
	previousFormatter := logrus.StandardLogger().Formatter
	logrus.SetOutput(&buf)
	logrus.SetFormatter(&logrus.JSONFormatter{})
	t.Cleanup(func() {
		logrus.SetOutput(previousOut)
		logrus.SetFormatter(previousFormatter)
	})
	return &buf
}

func lastAuditEntry(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) == 0 || lines[len(lines)-1] == "" {
		t.Fatalf("expected an audit log line, got %q", buf.String())
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &entry); err != nil {
		t.Fatalf("parse audit line %q: %v", lines[len(lines)-1], err)
	}
	return entry
}

// TestLogWebhookConfigWrite_FieldsAndSecretRedaction proves the audit line
// carries the correlation fields and never the raw secret.
func TestLogWebhookConfigWrite_FieldsAndSecretRedaction(t *testing.T) {
	buf := captureAuditLog(t)

	beforeURL := "https://old.example.com"
	afterURL := "https://new.example.com"
	before := &domainChatStorage.DeviceWebhookConfig{
		WebhookURL:    &beforeURL,
		WebhookSecret: "old-super-secret",
		WebhookEvents: "message",
	}
	after := &domainChatStorage.DeviceWebhookConfig{
		WebhookURL:    &afterURL,
		WebhookSecret: "new-super-secret",
		WebhookEvents: "message,message.ack",
	}

	logWebhookConfigWrite(
		webhookAuditSourceUpdateRoute,
		"dev-1",
		"628123456789@s.whatsapp.net",
		before,
		after,
	)

	entry := lastAuditEntry(t, buf)
	if entry["audit"] != "device_webhook_config_write" {
		t.Fatalf("expected audit marker, got %v", entry["audit"])
	}
	if entry["source"] != webhookAuditSourceUpdateRoute {
		t.Fatalf("expected source %q, got %v", webhookAuditSourceUpdateRoute, entry["source"])
	}
	if entry["device_id"] != "dev-1" {
		t.Fatalf("expected device_id dev-1, got %v", entry["device_id"])
	}
	if entry["jid_masked"] != "***pp.net" {
		t.Fatalf("expected jid masked to last 6, got %v", entry["jid_masked"])
	}
	changed, _ := entry["fields_changed"].(string)
	for _, field := range []string{"webhook_url", "webhook_secret", "webhook_events"} {
		if !strings.Contains(changed, field) {
			t.Fatalf("expected %q in fields_changed %q", field, changed)
		}
	}
	if strings.Contains(changed, "webhook_insecure_skip_verify") {
		t.Fatalf("did not expect insecure flag change in %q", changed)
	}
	if entry["webhook_secret_sha10"] != utils.SecretSHA10("new-super-secret") {
		t.Fatalf("expected sha10 of new secret, got %v", entry["webhook_secret_sha10"])
	}
	if entry["webhook_secret_set"] != true {
		t.Fatalf("expected webhook_secret_set true, got %v", entry["webhook_secret_set"])
	}

	raw := buf.String()
	for _, secret := range []string{"old-super-secret", "new-super-secret"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("audit log leaked raw secret %q: %s", secret, raw)
		}
	}
}

// TestLogWebhookConfigWrite_ClearedOverride covers the clear direction: the
// sha10 disappears and the secret field is reported as changed.
func TestLogWebhookConfigWrite_ClearedOverride(t *testing.T) {
	buf := captureAuditLog(t)

	beforeURL := "https://hook.example.com"
	before := &domainChatStorage.DeviceWebhookConfig{
		WebhookURL:    &beforeURL,
		WebhookSecret: "old-secret",
		WebhookEvents: "message",
	}
	after := &domainChatStorage.DeviceWebhookConfig{
		WebhookURL:    &beforeURL,
		WebhookSecret: "",
		WebhookEvents: "message",
	}

	logWebhookConfigWrite(webhookAuditSourceUpdateRoute, "dev-1", "628123456789@s.whatsapp.net", before, after)

	entry := lastAuditEntry(t, buf)
	if entry["webhook_secret_sha10"] != "" {
		t.Fatalf("expected empty sha10 after clear, got %v", entry["webhook_secret_sha10"])
	}
	if entry["webhook_secret_set"] != false {
		t.Fatalf("expected webhook_secret_set false after clear, got %v", entry["webhook_secret_set"])
	}
	if entry["fields_changed"] != "webhook_secret" {
		t.Fatalf("expected only webhook_secret changed, got %v", entry["fields_changed"])
	}
}

// TestLogWebhookConfigWrite_AddDeviceSnapshot covers the creation snapshot path:
// no previous config, so every configured field is reported.
func TestLogWebhookConfigWrite_AddDeviceSnapshot(t *testing.T) {
	buf := captureAuditLog(t)

	url := "https://hook.example.com"
	logWebhookConfigWrite(webhookAuditSourceAddDevice, "dev-2", "short", nil, &domainChatStorage.DeviceWebhookConfig{
		WebhookURL:    &url,
		WebhookSecret: "device-secret",
		WebhookEvents: "message",
	})

	entry := lastAuditEntry(t, buf)
	if entry["source"] != webhookAuditSourceAddDevice {
		t.Fatalf("expected source %q, got %v", webhookAuditSourceAddDevice, entry["source"])
	}
	if entry["jid_masked"] != "*****" {
		t.Fatalf("expected short jid fully masked, got %v", entry["jid_masked"])
	}
	changed, _ := entry["fields_changed"].(string)
	for _, field := range []string{"webhook_url", "webhook_secret", "webhook_events"} {
		if !strings.Contains(changed, field) {
			t.Fatalf("expected %q in fields_changed %q", field, changed)
		}
	}
	if strings.Contains(buf.String(), "device-secret") {
		t.Fatalf("audit log leaked raw secret: %s", buf.String())
	}
}

func TestMaskJIDLast6(t *testing.T) {
	cases := map[string]string{
		"":                            "",
		"123":                         "***",
		"628123456789@s.whatsapp.net": "***pp.net",
	}
	for jid, want := range cases {
		if got := maskJIDLast6(jid); got != want {
			t.Fatalf("maskJIDLast6(%q) = %q, want %q", jid, got, want)
		}
	}
}
