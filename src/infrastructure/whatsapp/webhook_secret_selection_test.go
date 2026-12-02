package whatsapp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
)

func hmacHexForTest(key []byte, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// TestSubmitWebhook_SecretSelection locks down the signing-key precedence that
// RET-819-H-FU2 depends on: a non-empty per-device secret overrides the env
// key, and an empty per-device secret (what clearing the override stores)
// falls back to the env key.
func TestSubmitWebhook_SecretSelection(t *testing.T) {
	originalEnvSecret := config.WhatsappWebhookSecret
	defer func() { config.WhatsappWebhookSecret = originalEnvSecret }()
	config.WhatsappWebhookSecret = "env-secret-key"

	cases := []struct {
		name         string
		deviceSecret string
		wantKey      string
	}{
		{name: "empty device secret falls back to env key", deviceSecret: "", wantKey: "env-secret-key"},
		{name: "device secret overrides env key", deviceSecret: "device-secret-key", wantKey: "device-secret-key"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotSignature, gotBody string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("failed to read forwarded body: %v", err)
				}
				gotBody = string(body)
				gotSignature = r.Header.Get("X-Hub-Signature-256")
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			deviceConfig := &chatstorage.DeviceWebhookConfig{WebhookSecret: tc.deviceSecret}
			if err := submitWebhook(context.Background(), map[string]any{"probe": "ret819"}, server.URL, deviceConfig); err != nil {
				t.Fatalf("submitWebhook returned error: %v", err)
			}

			want := "sha256=" + hmacHexForTest([]byte(tc.wantKey), []byte(gotBody))
			if gotSignature != want {
				t.Fatalf("signature = %s, want %s (signed with %s)", gotSignature, want, tc.wantKey)
			}

			otherKey := "env-secret-key"
			if tc.wantKey == otherKey {
				otherKey = "device-secret-key"
			}
			if gotSignature == "sha256="+hmacHexForTest([]byte(otherKey), []byte(gotBody)) {
				t.Fatalf("signature unexpectedly matches the other key %s", otherKey)
			}
		})
	}
}
