package usecase

import (
	"strings"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/sirupsen/logrus"
)

const (
	// webhookAuditSourceAddDevice marks a webhook config snapshot taken while a
	// device is created (AddDevice).
	webhookAuditSourceAddDevice = "handler:AddDevice"
	// webhookAuditSourceUpdateRoute marks a webhook config write performed
	// through PUT /devices/:device_id/webhook.
	webhookAuditSourceUpdateRoute = "handler:PUT /devices/:device_id/webhook"

	webhookAuditMessage = "device webhook config written"
)

// maskJIDLast6 keeps only the trailing six characters of a JID so audit lines
// can correlate a device without persisting a full phone number.
func maskJIDLast6(jid string) string {
	jid = strings.TrimSpace(jid)
	if jid == "" {
		return ""
	}
	if len(jid) <= 6 {
		return strings.Repeat("*", len(jid))
	}
	return "***" + jid[len(jid)-6:]
}

func webhookConfigURL(config *domainChatStorage.DeviceWebhookConfig) string {
	if config == nil || config.WebhookURL == nil {
		return ""
	}
	return strings.TrimSpace(*config.WebhookURL)
}

// webhookConfigFieldsChanged lists the webhook fields whose value differs
// between before (nil = no per-device override) and after.
func webhookConfigFieldsChanged(before, after *domainChatStorage.DeviceWebhookConfig) []string {
	changed := make([]string, 0, 4)
	if webhookConfigURL(before) != webhookConfigURL(after) {
		changed = append(changed, "webhook_url")
	}
	var beforeSecret, beforeEvents string
	var beforeInsecure bool
	if before != nil {
		beforeSecret = before.WebhookSecret
		beforeEvents = before.WebhookEvents
		beforeInsecure = before.WebhookInsecureSkipVerify
	}
	var afterSecret, afterEvents string
	var afterInsecure bool
	if after != nil {
		afterSecret = after.WebhookSecret
		afterEvents = after.WebhookEvents
		afterInsecure = after.WebhookInsecureSkipVerify
	}
	if beforeSecret != afterSecret {
		changed = append(changed, "webhook_secret")
	}
	if beforeEvents != afterEvents {
		changed = append(changed, "webhook_events")
	}
	if beforeInsecure != afterInsecure {
		changed = append(changed, "webhook_insecure_skip_verify")
	}
	return changed
}

// logWebhookConfigWrite emits the single audit line shared by every
// webhook-config write path. The raw secret is never logged: only its sha10.
func logWebhookConfigWrite(source, deviceID, jid string, before, after *domainChatStorage.DeviceWebhookConfig) {
	if after == nil {
		after = &domainChatStorage.DeviceWebhookConfig{}
	}
	logrus.WithFields(logrus.Fields{
		"audit":                "device_webhook_config_write",
		"source":               source,
		"device_id":            deviceID,
		"jid_masked":           maskJIDLast6(jid),
		"fields_changed":       strings.Join(webhookConfigFieldsChanged(before, after), ","),
		"webhook_secret_set":   strings.TrimSpace(after.WebhookSecret) != "",
		"webhook_secret_sha10": utils.SecretSHA10(after.WebhookSecret),
	}).Info(webhookAuditMessage)
}
