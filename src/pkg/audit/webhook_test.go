package audit

import (
	"bytes"
	"strings"
	"testing"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/sirupsen/logrus"
)

func urlPtr(v string) *string { return &v }

func TestSecretSHA10(t *testing.T) {
	// RET-819 receipts fingerprint secrets as sha10; the fingerprint must be
	// stable and must never equal the secret.
	got := SecretSHA10("rotate-me")
	if len(got) != 10 {
		t.Fatalf("expected 10-char fingerprint, got %q", got)
	}
	if got != SecretSHA10("rotate-me") {
		t.Fatal("fingerprint must be deterministic")
	}
	if got == "rotate-me" {
		t.Fatal("fingerprint must not equal the secret")
	}
	if SecretSHA10("") != "" {
		t.Fatalf("expected empty fingerprint for empty secret, got %q", SecretSHA10(""))
	}
}

func TestMaskJID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"18498837876@s.whatsapp.net", "18*******76@s.whatsapp.net"},
		{"12025550123-1234567890@g.us", "12******************90@g.us"},
		{"", ""},
		{"ab@s.whatsapp.net", "**@s.whatsapp.net"},
		{"12345", "12*45"},
		{"1234", "****"},
	}
	for _, tc := range cases {
		if got := MaskJID(tc.in); got != tc.want {
			t.Fatalf("MaskJID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSanitizeWebhookURL(t *testing.T) {
	if got := SanitizeWebhookURL("https://user:hunter2@hook.example.com/cb"); !strings.Contains(got, "redacted") || strings.Contains(got, "hunter2") {
		t.Fatalf("expected userinfo redacted, got %q", got)
	}
	if got := SanitizeWebhookURL("https://hook.example.com/cb"); got != "https://hook.example.com/cb" {
		t.Fatalf("expected clean URL unchanged, got %q", got)
	}
	if got := SanitizeWebhookURL(""); got != "" {
		t.Fatalf("expected empty URL to stay empty, got %q", got)
	}
}

func config(url, secret, events string, insecure bool) *domainChatStorage.DeviceWebhookConfig {
	var urlPtrValue *string
	if url != "" {
		urlPtrValue = urlPtr(url)
	}
	return &domainChatStorage.DeviceWebhookConfig{
		WebhookURL:                urlPtrValue,
		WebhookSecret:             secret,
		WebhookEvents:             events,
		WebhookInsecureSkipVerify: insecure,
	}
}

func TestWebhookConfigChangedFields(t *testing.T) {
	if got := WebhookConfigChangedFields(nil, nil); len(got) != 0 {
		t.Fatalf("expected no changes between nil configs, got %v", got)
	}

	created := WebhookConfigChangedFields(nil, config("https://hook.example.com", "s3cret", "message", true))
	wantCreated := []string{"webhook_events", "webhook_insecure_skip_verify", "webhook_secret", "webhook_url"}
	if strings.Join(created, ",") != strings.Join(wantCreated, ",") {
		t.Fatalf("expected creation diff %v, got %v", wantCreated, created)
	}

	before := config("https://old.example.com", "old-secret", "message", false)
	after := config("https://new.example.com", "old-secret", "message", false)
	if got := WebhookConfigChangedFields(before, after); strings.Join(got, ",") != "webhook_url" {
		t.Fatalf("expected only webhook_url changed, got %v", got)
	}

	rotated := config("https://old.example.com", "new-secret", "message", false)
	if got := WebhookConfigChangedFields(before, rotated); strings.Join(got, ",") != "webhook_secret" {
		t.Fatalf("expected only webhook_secret changed, got %v", got)
	}

	// Clearing the per-device override (secret back to env fallback) counts as
	// a secret change.
	cleared := config("https://old.example.com", "", "message", false)
	if got := WebhookConfigChangedFields(before, cleared); strings.Join(got, ",") != "webhook_secret" {
		t.Fatalf("expected only webhook_secret changed on clear, got %v", got)
	}
}

func captureAuditLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	logger := logrus.StandardLogger()
	oldOut, oldLevel, oldFmt := logger.Out, logger.Level, logger.Formatter
	logger.SetOutput(&buf)
	logger.SetLevel(logrus.InfoLevel)
	logger.SetFormatter(&logrus.TextFormatter{DisableColors: true})
	t.Cleanup(func() {
		logger.SetOutput(oldOut)
		logger.SetLevel(oldLevel)
		logger.SetFormatter(oldFmt)
	})
	return &buf
}

func TestLogWebhookConfigWrite_NeverLogsSecret(t *testing.T) {
	buf := captureAuditLog(t)

	LogWebhookConfigWrite(SourceRoute, "dev-1", "18498837876@s.whatsapp.net", nil,
		config("https://hook.example.com", "super-secret-value", "message,message.ack", true))

	line := buf.String()
	for _, want := range []string{
		"event=webhook_config_write",
		"source=route",
		"device_id=dev-1",
		"jid_masked=",
		MaskJID("18498837876@s.whatsapp.net"),
		"webhook_secret_sha10=" + SecretSHA10("super-secret-value"),
		"webhook_secret_source=device",
		"fields_changed=",
		"webhook_url=",
		"https://hook.example.com",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("audit line missing %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "super-secret-value") {
		t.Fatalf("audit line leaked the raw secret:\n%s", line)
	}
}

func TestLogWebhookConfigWrite_EnvFallback(t *testing.T) {
	buf := captureAuditLog(t)

	before := config("https://hook.example.com", "old-secret", "message", false)
	LogWebhookConfigWrite(SourceRoute, "dev-1", "18498837876@s.whatsapp.net", before, config("https://hook.example.com", "", "message", false))

	line := buf.String()
	if !strings.Contains(line, "webhook_secret_source=env_fallback") {
		t.Fatalf("expected env_fallback secret source:\n%s", line)
	}
	if strings.Contains(line, "old-secret") {
		t.Fatalf("audit line leaked the previous secret:\n%s", line)
	}
	if !strings.Contains(line, "fields_changed=") || !strings.Contains(line, "[webhook_secret]") {
		t.Fatalf("expected fields_changed=[webhook_secret]:\n%s", line)
	}
}

func TestLogWebhookConfigWrite_HandlerSource(t *testing.T) {
	buf := captureAuditLog(t)

	LogWebhookConfigWrite(SourceHandler, "dev-2", "", nil, config("https://hook.example.com", "", "", false))

	line := buf.String()
	if !strings.Contains(line, "source=handler") {
		t.Fatalf("expected source=handler on AddDevice audit:\n%s", line)
	}
	if !strings.Contains(line, "jid_masked=") {
		t.Fatalf("expected jid_masked field even for unknown jid:\n%s", line)
	}
}

func TestLogWebhookConfigWrite_NilAfterIgnored(t *testing.T) {
	buf := captureAuditLog(t)
	LogWebhookConfigWrite(SourceRoute, "dev-1", "", nil, nil)
	if buf.String() != "" {
		t.Fatalf("expected no log line for nil after-config, got %q", buf.String())
	}
}
