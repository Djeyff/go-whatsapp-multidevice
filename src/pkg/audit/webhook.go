// Package audit emits structured audit-log lines for security-relevant
// configuration writes. Every device webhook-config write (the AddDevice
// snapshot at creation and PUT /devices/:device_id/webhook) is audited with
// the device reference, the masked JID, the fields changed, and the secret
// fingerprint (sha10) — never the secret value itself (RET-819-H-FU2).
//
// The per-device webhook secret overrides the env key when signing forwarded
// webhooks (infrastructure/whatsapp/webhook.go), so a stale snapshot can only
// be diagnosed after the fact if every write is audited; these lines are that
// record.
package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"sort"
	"strings"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/sirupsen/logrus"
)

// Source values recorded on webhook-config audit lines, identifying which
// entry point performed the write.
const (
	// SourceHandler marks the AddDevice creation snapshot (POST /devices).
	SourceHandler = "handler"
	// SourceRoute marks the webhook-config update route
	// (PUT /devices/:device_id/webhook).
	SourceRoute = "route"
)

// SecretSHA10 returns the first 10 hex characters of sha256(secret) — the
// fingerprint used across RET-819 receipts. An empty secret maps to "" so
// callers can distinguish "no per-device secret (env fallback)" from a set
// one without ever handling the raw value.
func SecretSHA10(secret string) string {
	if secret == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])[:10]
}

// MaskJID masks the user part of a JID, keeping only the first and last two
// characters visible, e.g. 18498837876@s.whatsapp.net becomes
// 18*******76@s.whatsapp.net. Group jids keep their server suffix.
func MaskJID(jid string) string {
	jid = strings.TrimSpace(jid)
	if jid == "" {
		return ""
	}
	user, domain, hasDomain := strings.Cut(jid, "@")
	masked := maskUserPart(user)
	if !hasDomain {
		return masked
	}
	return masked + "@" + domain
}

func maskUserPart(user string) string {
	if user == "" {
		return ""
	}
	if len(user) <= 4 {
		return strings.Repeat("*", len(user))
	}
	return user[:2] + strings.Repeat("*", len(user)-4) + user[len(user)-2:]
}

// SanitizeWebhookURL strips embedded userinfo (user:password@) from a webhook
// URL before it is logged, returning the input unchanged when it does not
// parse (the route validates URLs before persisting them).
func SanitizeWebhookURL(raw string) string {
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if parsed.User != nil {
		parsed.User = url.User("redacted")
	}
	return parsed.String()
}

// WebhookConfigChangedFields diffs two webhook configs and returns the names
// of the fields that changed ("webhook_url", "webhook_secret",
// "webhook_events", "webhook_insecure_skip_verify"). A nil before-config means
// the write created the config (AddDevice snapshot), so every field that is
// set in after counts as changed. The result is never nil so log output stays
// stable.
func WebhookConfigChangedFields(before, after *domainChatStorage.DeviceWebhookConfig) []string {
	changed := make([]string, 0, 4)
	beforeURL, afterURL := webhookURLValue(before), webhookURLValue(after)
	if beforeURL != afterURL {
		changed = append(changed, "webhook_url")
	}
	beforeSecret, afterSecret := webhookSecretValue(before), webhookSecretValue(after)
	if beforeSecret != afterSecret {
		changed = append(changed, "webhook_secret")
	}
	beforeEvents, afterEvents := webhookEventsValue(before), webhookEventsValue(after)
	if beforeEvents != afterEvents {
		changed = append(changed, "webhook_events")
	}
	beforeInsecure, afterInsecure := webhookInsecureValue(before), webhookInsecureValue(after)
	if beforeInsecure != afterInsecure {
		changed = append(changed, "webhook_insecure_skip_verify")
	}
	sort.Strings(changed)
	return changed
}

// LogWebhookConfigWrite emits one structured audit line for a webhook-config
// write. The raw secret value is never included — only its sha10 fingerprint.
// A nil after-config is a programming error upstream and is ignored rather
// than logged with empty fields.
func LogWebhookConfigWrite(source, deviceID, jid string, before, after *domainChatStorage.DeviceWebhookConfig) {
	if after == nil {
		return
	}
	secretSource := "env_fallback"
	secretSHA10 := ""
	if after.WebhookSecret != "" {
		secretSource = "device"
		secretSHA10 = SecretSHA10(after.WebhookSecret)
	}

	logrus.WithFields(logrus.Fields{
		"event":                        "webhook_config_write",
		"source":                       source,
		"device_id":                    deviceID,
		"jid_masked":                   MaskJID(jid),
		"fields_changed":               WebhookConfigChangedFields(before, after),
		"webhook_url":                  SanitizeWebhookURL(webhookURLValue(after)),
		"webhook_events":               after.WebhookEvents,
		"webhook_insecure_skip_verify": after.WebhookInsecureSkipVerify,
		"webhook_secret_sha10":         secretSHA10,
		"webhook_secret_source":        secretSource,
	}).Info("webhook config write")
}

func webhookURLValue(config *domainChatStorage.DeviceWebhookConfig) string {
	if config == nil || config.WebhookURL == nil {
		return ""
	}
	return *config.WebhookURL
}

func webhookSecretValue(config *domainChatStorage.DeviceWebhookConfig) string {
	if config == nil {
		return ""
	}
	return config.WebhookSecret
}

func webhookEventsValue(config *domainChatStorage.DeviceWebhookConfig) string {
	if config == nil {
		return ""
	}
	return config.WebhookEvents
}

func webhookInsecureValue(config *domainChatStorage.DeviceWebhookConfig) bool {
	if config == nil {
		return false
	}
	return config.WebhookInsecureSkipVerify
}
