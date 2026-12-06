package rest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/rest/middleware"
	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/basicauth"
)

// webhookRouteStubUsecase implements IDeviceUsecase by embedding the interface
// and emulating the one device row + webhook override the route touches.
type webhookRouteStubUsecase struct {
	domainDevice.IDeviceUsecase
	device       *domainDevice.Device
	config       *chatstorage.DeviceWebhookConfig
	getDeviceErr error
	setCalls     int
	lastConfig   *chatstorage.DeviceWebhookConfig
}

func (s *webhookRouteStubUsecase) GetDevice(_ context.Context, _ string) (*domainDevice.Device, error) {
	if s.getDeviceErr != nil {
		return nil, s.getDeviceErr
	}
	device := *s.device
	return &device, nil
}

func (s *webhookRouteStubUsecase) GetDeviceWebhookConfig(_ context.Context, _ string) (*chatstorage.DeviceWebhookConfig, error) {
	if s.config == nil {
		return nil, nil
	}
	copied := *s.config
	return &copied, nil
}

func (s *webhookRouteStubUsecase) SetDeviceWebhookConfig(_ context.Context, _ string, config *chatstorage.DeviceWebhookConfig) error {
	if s.getDeviceErr != nil {
		return s.getDeviceErr
	}
	s.setCalls++
	s.lastConfig = config
	url := ""
	if config.WebhookURL != nil {
		url = *config.WebhookURL
	}
	s.config = &chatstorage.DeviceWebhookConfig{
		WebhookURL:                &url,
		WebhookSecret:             config.WebhookSecret,
		WebhookEvents:             config.WebhookEvents,
		WebhookInsecureSkipVerify: config.WebhookInsecureSkipVerify,
	}
	return nil
}

func newWebhookRouteTestApp(t *testing.T, stub *webhookRouteStubUsecase, withAuth bool) *fiber.App {
	t.Helper()
	app := fiber.New()
	app.Use(middleware.Recovery())
	if withAuth {
		app.Use(basicauth.New(basicauth.Config{
			Users: map[string]string{"user": "pass"},
		}))
	}
	InitRestDevice(app, stub)
	return app
}

func newWebhookRouteStub() *webhookRouteStubUsecase {
	return &webhookRouteStubUsecase{
		device: &domainDevice.Device{
			ID:          "dev-1",
			DisplayName: "Device One",
			JID:         "628123456789@s.whatsapp.net",
			State:       domainDevice.DeviceStateLoggedIn,
		},
	}
}

func doWebhookPut(t *testing.T, app *fiber.App, body string, authorized bool) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/devices/dev-1/webhook", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if authorized {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("user:pass")))
	}
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	return resp
}

func decodeWebhookRouteResponse(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	var parsed struct {
		Results map[string]any `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return parsed.Results
}

// TestUpdateDeviceWebhook_RequiresBasicAuth proves the route sits behind the
// same basic-auth gate as the rest of the device API.
func TestUpdateDeviceWebhook_RequiresBasicAuth(t *testing.T) {
	stub := newWebhookRouteStub()
	app := newWebhookRouteTestApp(t, stub, true)

	resp := doWebhookPut(t, app, `{"url":"https://hook.example.com","events":["message"]}`, false)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without basic auth, got %d", resp.StatusCode)
	}
	if stub.setCalls != 0 {
		t.Fatalf("expected no write without auth, got %d calls", stub.setCalls)
	}

	resp = doWebhookPut(t, app, `{"url":"https://hook.example.com","events":["message"]}`, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with basic auth, got %d", resp.StatusCode)
	}
}

// TestUpdateDeviceWebhook_SetsOverride verifies an explicit secret is persisted
// and never echoed back: only its sha10 appears in the response.
func TestUpdateDeviceWebhook_SetsOverride(t *testing.T) {
	stub := newWebhookRouteStub()
	app := newWebhookRouteTestApp(t, stub, false)

	const secret = "rotated-device-secret"
	resp := doWebhookPut(t, app, `{
		"url":"https://hook.example.com",
		"events":["message","message.ack","message"],
		"secret":"`+secret+`"
	}`, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	if stub.lastConfig == nil {
		t.Fatal("expected SetDeviceWebhookConfig to be called")
	}
	if stub.lastConfig.WebhookSecret != secret {
		t.Fatalf("expected secret override %q, got %q", secret, stub.lastConfig.WebhookSecret)
	}
	if stub.lastConfig.WebhookEvents != "message,message.ack" {
		t.Fatalf("expected de-duplicated events, got %q", stub.lastConfig.WebhookEvents)
	}
	if stub.lastConfig.WebhookURL == nil || *stub.lastConfig.WebhookURL != "https://hook.example.com" {
		t.Fatalf("expected url override, got %v", stub.lastConfig.WebhookURL)
	}

	results := decodeWebhookRouteResponse(t, resp)
	if results["webhook_secret_set"] != true {
		t.Fatalf("expected webhook_secret_set true, got %v", results["webhook_secret_set"])
	}
	if results["webhook_secret_sha10"] != utils.SecretSHA10(secret) {
		t.Fatalf("expected sha10 %q, got %v", utils.SecretSHA10(secret), results["webhook_secret_sha10"])
	}
	raw, err := json.Marshal(results)
	if err != nil {
		t.Fatalf("marshal results: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("response leaked the raw webhook secret: %s", raw)
	}
}

// TestUpdateDeviceWebhook_ClearsOverride covers omitted / empty / null secret:
// all clear the per-device override so signing falls back to the env secret.
func TestUpdateDeviceWebhook_ClearsOverride(t *testing.T) {
	for name, body := range map[string]string{
		"omitted": `{"url":"https://hook.example.com","events":["message"]}`,
		"empty":   `{"url":"https://hook.example.com","events":["message"],"secret":""}`,
		"null":    `{"url":"https://hook.example.com","events":["message"],"secret":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			stub := newWebhookRouteStub()
			stub.config = &chatstorage.DeviceWebhookConfig{WebhookSecret: "old-override"}
			app := newWebhookRouteTestApp(t, stub, false)

			resp := doWebhookPut(t, app, body, true)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("expected 200, got %d", resp.StatusCode)
			}
			if stub.lastConfig == nil || stub.lastConfig.WebhookSecret != "" {
				t.Fatalf("expected cleared override, got %+v", stub.lastConfig)
			}
			results := decodeWebhookRouteResponse(t, resp)
			if results["webhook_secret_set"] != false {
				t.Fatalf("expected webhook_secret_set false, got %v", results["webhook_secret_set"])
			}
			if results["webhook_secret_sha10"] != "" {
				t.Fatalf("expected empty sha10 after clear, got %v", results["webhook_secret_sha10"])
			}
		})
	}
}

// TestUpdateDeviceWebhook_RejectsBadInput proves validation happens before any
// write.
func TestUpdateDeviceWebhook_RejectsBadInput(t *testing.T) {
	cases := map[string]string{
		"missing url":  `{"events":["message"]}`,
		"relative url": `{"url":"/hook","events":["message"]}`,
		"ftp url":      `{"url":"ftp://hook.example.com","events":["message"]}`,
		"empty events": `{"url":"https://hook.example.com","events":[]}`,
		"bad event":    `{"url":"https://hook.example.com","events":["message;rm -rf"]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			stub := newWebhookRouteStub()
			app := newWebhookRouteTestApp(t, stub, false)
			resp := doWebhookPut(t, app, body, true)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", resp.StatusCode)
			}
			if stub.setCalls != 0 {
				t.Fatalf("expected no write for invalid input, got %d calls", stub.setCalls)
			}
		})
	}
}

// TestUpdateDeviceWebhook_DeviceNotFound maps an unknown device to 404.
func TestUpdateDeviceWebhook_DeviceNotFound(t *testing.T) {
	stub := newWebhookRouteStub()
	stub.getDeviceErr = pkgError.ErrDeviceNotFound
	app := newWebhookRouteTestApp(t, stub, false)

	resp := doWebhookPut(t, app, `{"url":"https://hook.example.com","events":["message"]}`, true)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", resp.StatusCode)
	}
	if stub.setCalls != 0 {
		t.Fatalf("expected no write for missing device, got %d calls", stub.setCalls)
	}
}

// TestUpdateDeviceWebhook_PreservesInsecureFlagWhenOmitted makes sure the route
// does not silently reset the existing TLS setting.
func TestUpdateDeviceWebhook_PreservesInsecureFlagWhenOmitted(t *testing.T) {
	stub := newWebhookRouteStub()
	stub.config = &chatstorage.DeviceWebhookConfig{
		WebhookSecret:             "",
		WebhookInsecureSkipVerify: true,
	}
	app := newWebhookRouteTestApp(t, stub, false)

	resp := doWebhookPut(t, app, `{"url":"https://hook.example.com","events":["message"]}`, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if stub.lastConfig == nil || !stub.lastConfig.WebhookInsecureSkipVerify {
		t.Fatalf("expected insecure skip verify to be preserved, got %+v", stub.lastConfig)
	}
}
