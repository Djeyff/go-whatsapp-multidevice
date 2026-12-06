package whatsapp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
)

// TestSubmitWebhook_SecretResolution proves the signing key selection that the
// PUT route relies on: a non-empty per-device secret wins, and an empty
// per-device secret (cleared override) falls back to the env secret.
func TestSubmitWebhook_SecretResolution(t *testing.T) {
	originalSecret := config.WhatsappWebhookSecret
	t.Cleanup(func() { config.WhatsappWebhookSecret = originalSecret })
	config.WhatsappWebhookSecret = "env-secret"

	payload := map[string]any{
		"device_id": "628123456789@s.whatsapp.net",
		"event":     "message",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	cases := []struct {
		name         string
		deviceConfig *chatstorage.DeviceWebhookConfig
		expectedKey  string
	}{
		{
			name:         "empty device secret falls back to env",
			deviceConfig: &chatstorage.DeviceWebhookConfig{WebhookSecret: ""},
			expectedKey:  "env-secret",
		},
		{
			name:         "nil device config falls back to env",
			deviceConfig: nil,
			expectedKey:  "env-secret",
		},
		{
			name:         "device secret overrides env",
			deviceConfig: &chatstorage.DeviceWebhookConfig{WebhookSecret: "device-secret"},
			expectedKey:  "device-secret",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotSignature string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotSignature = r.Header.Get("X-Hub-Signature-256")
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			if err := submitWebhook(context.Background(), payload, server.URL, tc.deviceConfig); err != nil {
				t.Fatalf("submit webhook: %v", err)
			}

			expected, err := utils.GetMessageDigestOrSignature(body, []byte(tc.expectedKey))
			if err != nil {
				t.Fatalf("compute expected signature: %v", err)
			}
			if gotSignature != "sha256="+expected {
				t.Fatalf("expected signature for %q, got %q", tc.expectedKey, gotSignature)
			}
		})
	}
}
