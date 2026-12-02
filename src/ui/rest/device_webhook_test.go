package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/audit"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/rest/middleware"
	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/basicauth"
	"github.com/sirupsen/logrus"
)

const (
	webhookStubDeviceID  = "dev-1"
	webhookStubJID       = "18498837876@s.whatsapp.net"
	webhookStubMaskedJID = "18*******76@s.whatsapp.net"
	webhookStubURL       = "https://hook.example.com/callback"
	webhookTestSecret    = "device-secret-xyz"
)

// webhookConfigStubUsecase implements domainDevice.IDeviceUsecase by embedding
// the interface while keeping the webhook config in memory, so the route can be
// exercised end to end without a live device manager.
type webhookConfigStubUsecase struct {
	domainDevice.IDeviceUsecase
	existing *domainChatStorage.DeviceWebhookConfig
	received *domainChatStorage.DeviceWebhookConfig
	setErr   error
}

func (s *webhookConfigStubUsecase) GetDevice(_ context.Context, deviceID string) (*domainDevice.Device, error) {
	return &domainDevice.Device{
		ID:          deviceID,
		JID:         webhookStubJID,
		DisplayName: "Device One",
		State:       domainDevice.DeviceStateLoggedIn,
	}, nil
}

func (s *webhookConfigStubUsecase) GetDeviceWebhookConfig(_ context.Context, _ string) (*domainChatStorage.DeviceWebhookConfig, error) {
	if s.existing == nil {
		return nil, nil
	}
	return s.existing, nil
}

func (s *webhookConfigStubUsecase) SetDeviceWebhookConfig(_ context.Context, _ string, config *domainChatStorage.DeviceWebhookConfig) error {
	if s.setErr != nil {
		return s.setErr
	}
	s.received = config
	s.existing = config
	return nil
}

func (s *webhookConfigStubUsecase) AddDevice(_ context.Context, deviceID string, webhook *domainChatStorage.DeviceWebhookConfig) (*domainDevice.Device, error) {
	s.received = webhook
	return &domainDevice.Device{ID: deviceID, JID: webhookStubJID}, nil
}

func newWebhookConfigTestApp(stub *webhookConfigStubUsecase) *fiber.App {
	app := fiber.New()
	app.Use(middleware.Recovery())
	InitRestDevice(app, stub)
	return app
}

// newBasicAuthWebhookTestApp mirrors the production wiring order in
// cmd/rest.go: app-level basic auth first, then InitRestDevice — proving the
// route answers 401 without credentials.
func newBasicAuthWebhookTestApp(stub *webhookConfigStubUsecase) *fiber.App {
	app := fiber.New()
	app.Use(middleware.Recovery())
	app.Use(basicauth.New(basicauth.Config{
		Users: map[string]string{"admin": "operator-pw"},
	}))
	InitRestDevice(app, stub)
	return app
}

func captureRestAuditLog(t *testing.T) *bytes.Buffer {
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

func putWebhookConfig(app *fiber.App, deviceID, body string, withAuth bool) *http.Response {
	req := httptest.NewRequest(http.MethodPut, "/devices/"+deviceID+"/webhook", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if withAuth {
		req.SetBasicAuth("admin", "operator-pw")
	}
	resp, err := app.Test(req)
	if err != nil {
		panic(err)
	}
	return resp
}

func decodeWebhookResponse(t *testing.T, resp *http.Response) (map[string]any, string) {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}
	var parsed struct {
		Status  int            `json:"status"`
		Code    string         `json:"code"`
		Results map[string]any `json:"results"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("failed to decode response %q: %v", raw, err)
	}
	return parsed.Results, string(raw)
}

// TestUpdateDeviceWebhookConfig_RequiresBasicAuth proves the route sits behind
// the app-level basic auth the same way the other device management routes do
// (same registration order as cmd/rest.go).
func TestUpdateDeviceWebhookConfig_RequiresBasicAuth(t *testing.T) {
	stub := &webhookConfigStubUsecase{}
	app := newBasicAuthWebhookTestApp(stub)

	body := `{"webhook_url": "` + webhookStubURL + `"}`
	if resp := putWebhookConfig(app, webhookStubDeviceID, body, false); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without basic auth, got %d", resp.StatusCode)
	}
	if stub.received != nil {
		t.Fatal("usecase must not be called without basic auth")
	}

	resp := putWebhookConfig(app, webhookStubDeviceID, body, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid basic auth, got %d", resp.StatusCode)
	}
	if stub.received == nil {
		t.Fatal("expected SetDeviceWebhookConfig to be called with valid basic auth")
	}
}

// TestUpdateDeviceWebhookConfig_SetsOverride covers the override-set path:
// the secret reaches the usecase, the response carries the sha10 fingerprint
// instead of the secret, and neither response nor logs contain the raw value.
func TestUpdateDeviceWebhookConfig_SetsOverride(t *testing.T) {
	stub := &webhookConfigStubUsecase{}
	app := newWebhookConfigTestApp(stub)
	logBuf := captureRestAuditLog(t)

	body := `{
		"webhook_url": "` + webhookStubURL + `",
		"webhook_secret": "` + webhookTestSecret + `",
		"webhook_events": "message,message.ack",
		"webhook_insecure_skip_verify": true
	}`
	resp := putWebhookConfig(app, webhookStubDeviceID, body, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	if stub.received == nil {
		t.Fatal("expected SetDeviceWebhookConfig to be called")
	}
	if stub.received.WebhookSecret != webhookTestSecret {
		t.Fatalf("expected override secret to be stored, got %q", stub.received.WebhookSecret)
	}
	if stub.received.WebhookEvents != "message,message.ack" {
		t.Fatalf("expected events to be stored, got %q", stub.received.WebhookEvents)
	}
	if !stub.received.WebhookInsecureSkipVerify {
		t.Fatal("expected insecure_skip_verify to be stored as true")
	}

	results, raw := decodeWebhookResponse(t, resp)
	if results["webhook_secret_sha10"] != audit.SecretSHA10(webhookTestSecret) {
		t.Fatalf("expected sha10 fingerprint in response, got %v", results["webhook_secret_sha10"])
	}
	if results["webhook_secret_source"] != "device" {
		t.Fatalf("expected device secret source, got %v", results["webhook_secret_source"])
	}
	if strings.Contains(raw, webhookTestSecret) {
		t.Fatalf("response leaked the raw secret: %s", raw)
	}
	logLine := logBuf.String()
	if strings.Contains(logLine, webhookTestSecret) {
		t.Fatalf("logs leaked the raw secret: %s", logLine)
	}
	if !strings.Contains(logLine, "source=route") ||
		!strings.Contains(logLine, "device_id="+webhookStubDeviceID) ||
		!strings.Contains(logLine, webhookStubMaskedJID) ||
		!strings.Contains(logLine, "webhook_secret_sha10="+audit.SecretSHA10(webhookTestSecret)) {
		t.Fatalf("audit line missing required fields: %s", logLine)
	}
	if !strings.Contains(logLine, "fields_changed=") ||
		!strings.Contains(logLine, "[webhook_events webhook_insecure_skip_verify webhook_secret webhook_url]") {
		t.Fatalf("expected all creation fields in fields_changed: %s", logLine)
	}
}

// TestUpdateDeviceWebhookConfig_SecretOmittedFallsBackToEnv covers the
// env-fallback contract: an omitted or empty secret stores "" so webhook
// signing resolves to config.WhatsappWebhookSecret.
func TestUpdateDeviceWebhookConfig_SecretOmittedFallsBackToEnv(t *testing.T) {
	for _, body := range []string{
		`{"webhook_url": "` + webhookStubURL + `"}`,
		`{"webhook_url": "` + webhookStubURL + `", "webhook_secret": ""}`,
	} {
		stub := &webhookConfigStubUsecase{}
		app := newWebhookConfigTestApp(stub)
		logBuf := captureRestAuditLog(t)

		resp := putWebhookConfig(app, webhookStubDeviceID, body, false)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 for body %s, got %d", body, resp.StatusCode)
		}
		if stub.received == nil || stub.received.WebhookSecret != "" {
			t.Fatalf("expected empty stored secret for body %s, got %+v", body, stub.received)
		}
		results, raw := decodeWebhookResponse(t, resp)
		if results["webhook_secret_source"] != "env_fallback" {
			t.Fatalf("expected env_fallback source for body %s, got %v", body, results["webhook_secret_source"])
		}
		if results["webhook_secret_sha10"] != "" {
			t.Fatalf("expected empty sha10 for env fallback, got %v", results["webhook_secret_sha10"])
		}
		if strings.Contains(raw, webhookTestSecret) || strings.Contains(logBuf.String(), webhookTestSecret) {
			t.Fatalf("unexpected secret leak for body %s", body)
		}
	}
}

// TestUpdateDeviceWebhookConfig_SecretExplicitClear covers the explicit
// null/"clear" forms: the per-device override is cleared and the audit diff
// names webhook_secret as the changed field.
func TestUpdateDeviceWebhookConfig_SecretExplicitClear(t *testing.T) {
	for _, body := range []string{
		`{"webhook_url": "` + webhookStubURL + `", "webhook_secret": null}`,
		`{"webhook_url": "` + webhookStubURL + `", "webhook_secret": "clear"}`,
	} {
		stub := &webhookConfigStubUsecase{
			existing: &domainChatStorage.DeviceWebhookConfig{
				WebhookURL:    strPtr(webhookStubURL),
				WebhookSecret: webhookTestSecret,
			},
		}
		app := newWebhookConfigTestApp(stub)
		logBuf := captureRestAuditLog(t)

		resp := putWebhookConfig(app, webhookStubDeviceID, body, false)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 for body %s, got %d", body, resp.StatusCode)
		}
		if stub.received == nil || stub.received.WebhookSecret != "" {
			t.Fatalf("expected override cleared for body %s, got %+v", body, stub.received)
		}
		results, _ := decodeWebhookResponse(t, resp)
		if results["webhook_secret_source"] != "env_fallback" {
			t.Fatalf("expected env_fallback after clear, got %v", results["webhook_secret_source"])
		}
		if !strings.Contains(logBuf.String(), "fields_changed=") || !strings.Contains(logBuf.String(), "[webhook_secret]") {
			t.Fatalf("expected webhook_secret in fields_changed for body %s: %s", body, logBuf.String())
		}
		if strings.Contains(logBuf.String(), webhookTestSecret) {
			t.Fatalf("logs leaked the previous secret for body %s", body)
		}
	}
}

// TestUpdateDeviceWebhookConfig_Validation checks the url + events validation
// contract: a bad url or a malformed event list is rejected with 400 and the
// usecase is never invoked.
func TestUpdateDeviceWebhookConfig_Validation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"missing url", `{}`},
		{"invalid url", `{"webhook_url": "not-a-url"}`},
		{"non-http scheme", `{"webhook_url": "ftp://hook.example.com"}`},
		{"missing host", `{"webhook_url": "https://"}`},
		{"bad event token", `{"webhook_url": "` + webhookStubURL + `", "webhook_events": "message;drop table"}`},
		{"non-string secret", `{"webhook_url": "` + webhookStubURL + `", "webhook_secret": 42}`},
		{"invalid body", `not-json`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &webhookConfigStubUsecase{}
			app := newWebhookConfigTestApp(stub)

			resp := putWebhookConfig(app, webhookStubDeviceID, tc.body, false)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected 400 for %s, got %d", tc.body, resp.StatusCode)
			}
			if stub.received != nil {
				t.Fatalf("usecase must not be called for invalid body %s", tc.body)
			}
		})
	}
}

// TestUpdateDeviceWebhookConfig_NotFound verifies an unknown device surfaces
// the usecase's device-not-found error as a 404 (recovery middleware).
func TestUpdateDeviceWebhookConfig_NotFound(t *testing.T) {
	stub := &webhookConfigStubUsecase{setErr: pkgError.ErrDeviceNotFound}
	app := newWebhookConfigTestApp(stub)

	resp := putWebhookConfig(app, "missing-device", `{"webhook_url": "`+webhookStubURL+`"}`, false)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown device, got %d", resp.StatusCode)
	}
}

// TestAddDevice_AuditsWebhookConfigSnapshot proves the AddDevice creation
// snapshot still forwards the exact config (snapshot behaviour unchanged) and
// now also emits the audit line with source=handler and no secret value.
func TestAddDevice_AuditsWebhookConfigSnapshot(t *testing.T) {
	stub := &webhookConfigStubUsecase{}
	app := fiber.New()
	app.Use(middleware.Recovery())
	controller := Device{Service: stub}
	app.Post("/devices", controller.AddDevice)
	logBuf := captureRestAuditLog(t)

	body := `{
		"device_id": "dev-2",
		"webhook_url": "` + webhookStubURL + `",
		"webhook_secret": "` + webhookTestSecret + `",
		"webhook_events": "message",
		"webhook_insecure_skip_verify": false
	}`
	req := httptest.NewRequest(http.MethodPost, "/devices", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	// Snapshot behaviour unchanged: the usecase still receives the exact
	// webhook config from the request.
	if stub.received == nil {
		t.Fatal("expected AddDevice to receive the webhook config")
	}
	if stub.received.WebhookSecret != webhookTestSecret ||
		stub.received.WebhookEvents != "message" ||
		stub.received.WebhookInsecureSkipVerify {
		t.Fatalf("AddDevice snapshot behaviour changed: %+v", stub.received)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}
	if strings.Contains(string(raw), webhookTestSecret) {
		t.Fatalf("AddDevice response leaked the secret: %s", raw)
	}

	logLine := logBuf.String()
	if !strings.Contains(logLine, "source=handler") ||
		!strings.Contains(logLine, "device_id=dev-2") ||
		!strings.Contains(logLine, webhookStubMaskedJID) ||
		!strings.Contains(logLine, "webhook_secret_sha10="+audit.SecretSHA10(webhookTestSecret)) {
		t.Fatalf("expected AddDevice audit line: %s", logLine)
	}
	if strings.Contains(logLine, webhookTestSecret) {
		t.Fatalf("AddDevice audit leaked the secret: %s", logLine)
	}
}

// TestAddDevice_NoWebhookFields_NoAuditLine proves a plain device creation
// (no webhook config write) emits no audit line.
func TestAddDevice_NoWebhookFields_NoAuditLine(t *testing.T) {
	stub := &webhookConfigStubUsecase{}
	app := fiber.New()
	app.Use(middleware.Recovery())
	controller := Device{Service: stub}
	app.Post("/devices", controller.AddDevice)
	logBuf := captureRestAuditLog(t)

	req := httptest.NewRequest(http.MethodPost, "/devices", strings.NewReader(`{"device_id": "dev-3"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if stub.received != nil {
		t.Fatalf("expected nil webhook config, got %+v", stub.received)
	}
	if strings.Contains(logBuf.String(), "webhook_config_write") {
		t.Fatalf("unexpected audit line without a webhook config write: %s", logBuf.String())
	}
}

func strPtr(v string) *string { return &v }
