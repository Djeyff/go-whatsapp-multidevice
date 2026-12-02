package rest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/audit"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/gofiber/fiber/v2"
)

type Device struct {
	Service device.IDeviceUsecase
}

func InitRestDevice(app fiber.Router, service device.IDeviceUsecase) Device {
	rest := Device{Service: service}

	app.Get("/devices", rest.ListDevices)
	app.Post("/devices", rest.AddDevice)

	app.Get("/devices/:device_id", rest.GetDevice)
	app.Delete("/devices/:device_id", rest.RemoveDevice)
	app.Put("/devices/:device_id/webhook", rest.UpdateDeviceWebhookConfig)

	app.Get("/devices/:device_id/login", rest.LoginDevice)
	app.Post("/devices/:device_id/login/code", rest.LoginDeviceWithCode)
	app.Post("/devices/:device_id/logout", rest.LogoutDevice)
	app.Post("/devices/:device_id/reconnect", rest.ReconnectDevice)
	app.Post("/devices/:device_id/history-sync/full", rest.RequestFullHistorySync)
	app.Get("/devices/:device_id/status", rest.Status)

	return rest
}

func (handler *Device) ListDevices(c *fiber.Ctx) error {
	devices, err := handler.Service.ListDevices(c.UserContext())
	utils.PanicIfNeeded(err)

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "List devices",
		Results: devices,
	})
}

func (handler *Device) GetDevice(c *fiber.Ctx) error {
	deviceID := c.Params("device_id")
	device, err := handler.Service.GetDevice(c.UserContext(), deviceID)
	utils.PanicIfNeeded(err)

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "Device info",
		Results: device,
	})
}

func (handler *Device) AddDevice(c *fiber.Ctx) error {
	var req struct {
		DeviceID                  string `json:"device_id"`
		WebhookURL                string `json:"webhook_url"`
		WebhookSecret             string `json:"webhook_secret"`
		WebhookEvents             string `json:"webhook_events"`
		WebhookInsecureSkipVerify bool   `json:"webhook_insecure_skip_verify"`
	}

	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ResponseData{
			Status:  400,
			Code:    "BAD_REQUEST",
			Message: "Invalid request body",
			Results: nil,
		})
	}

	var webhook *chatstorage.DeviceWebhookConfig
	if strings.TrimSpace(req.WebhookURL) != "" ||
		strings.TrimSpace(req.WebhookSecret) != "" ||
		strings.TrimSpace(req.WebhookEvents) != "" ||
		req.WebhookInsecureSkipVerify {
		webhookURL := strings.TrimSpace(req.WebhookURL)
		webhook = &chatstorage.DeviceWebhookConfig{
			WebhookURL:                &webhookURL,
			WebhookSecret:             strings.TrimSpace(req.WebhookSecret),
			WebhookEvents:             strings.TrimSpace(req.WebhookEvents),
			WebhookInsecureSkipVerify: req.WebhookInsecureSkipVerify,
		}
	}

	device, err := handler.Service.AddDevice(c.UserContext(), req.DeviceID, webhook)
	utils.PanicIfNeeded(err)

	// Audit every webhook-config write (RET-819-H-FU2): the creation snapshot
	// is what can silently override the env key after a rotation, so it must
	// leave a trace with the secret fingerprint only.
	if webhook != nil {
		audit.LogWebhookConfigWrite(audit.SourceHandler, device.ID, device.JID, nil, webhook)
	}

	result := map[string]any{
		"id":           device.ID,
		"display_name": device.DisplayName,
		"jid":          device.JID,
		"state":        device.State,
		"created_at":   device.CreatedAt,
	}

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "Device added",
		Results: result,
	})
}

func (handler *Device) RemoveDevice(c *fiber.Ctx) error {
	deviceID := c.Params("device_id")
	err := handler.Service.RemoveDevice(c.UserContext(), deviceID)
	utils.PanicIfNeeded(err)

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "Device removed",
		Results: nil,
	})
}

func (handler *Device) LoginDevice(c *fiber.Ctx) error {
	deviceID := c.Params("device_id")
	err := handler.Service.LoginDevice(c.UserContext(), deviceID)
	utils.PanicIfNeeded(err)

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "Login started",
		Results: map[string]any{"device_id": deviceID},
	})
}

func (handler *Device) LoginDeviceWithCode(c *fiber.Ctx) error {
	deviceID := c.Params("device_id")
	code, err := handler.Service.LoginDeviceWithCode(c.UserContext(), deviceID, c.Query("phone"))
	utils.PanicIfNeeded(err)

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "Login with code started",
		Results: map[string]any{
			"device_id": deviceID,
			"pair_code": code,
		},
	})
}

func (handler *Device) LogoutDevice(c *fiber.Ctx) error {
	deviceID := c.Params("device_id")
	err := handler.Service.LogoutDevice(c.UserContext(), deviceID)
	utils.PanicIfNeeded(err)

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "Logout requested",
		Results: nil,
	})
}

func (handler *Device) ReconnectDevice(c *fiber.Ctx) error {
	deviceID := c.Params("device_id")
	err := handler.Service.ReconnectDevice(c.UserContext(), deviceID)
	utils.PanicIfNeeded(err)

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "Reconnect requested",
		Results: nil,
	})
}

func (handler *Device) RequestFullHistorySync(c *fiber.Ctx) error {
	deviceID := strings.TrimSpace(c.Params("device_id"))
	if deviceID == "" {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ResponseData{
			Status:  fiber.StatusBadRequest,
			Code:    "BAD_REQUEST",
			Message: "device_id is required",
			Results: nil,
		})
	}

	days := c.QueryInt("days", 0)
	if len(c.Body()) > 0 {
		var req struct {
			Days int `json:"days"`
		}
		if err := c.BodyParser(&req); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(utils.ResponseData{
				Status:  400,
				Code:    "BAD_REQUEST",
				Message: "Invalid request body",
				Results: nil,
			})
		}
		if req.Days > 0 {
			days = req.Days
		}
	}

	result, err := handler.Service.RequestFullHistorySync(c.UserContext(), deviceID, days)
	if err != nil {
		return fullHistorySyncErrorResponse(c, err)
	}

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "Full history sync requested",
		Results: result,
	})
}

func fullHistorySyncErrorResponse(c *fiber.Ctx, err error) error {
	message := err.Error()
	status := fiber.StatusInternalServerError
	code := "FULL_HISTORY_SYNC_ERROR"

	switch {
	case strings.Contains(message, "device id is required"):
		status = fiber.StatusBadRequest
		code = "BAD_REQUEST"
	case strings.Contains(message, "not found"):
		status = fiber.StatusNotFound
		code = "DEVICE_NOT_FOUND"
	case strings.Contains(message, "not logged in"), strings.Contains(message, "not connected"), strings.Contains(message, "client not initialized"):
		status = fiber.StatusConflict
		code = "DEVICE_NOT_READY"
	case strings.Contains(message, "cooldown active"):
		status = fiber.StatusTooManyRequests
		code = "HISTORY_SYNC_COOLDOWN"
	case strings.Contains(message, "request full history sync"):
		status = fiber.StatusBadGateway
		code = "FULL_HISTORY_SYNC_SEND_FAILED"
	}

	return c.Status(status).JSON(utils.ResponseData{
		Status:  status,
		Code:    code,
		Message: message,
		Results: nil,
	})
}

func (handler *Device) Status(c *fiber.Ctx) error {
	deviceID := c.Params("device_id")
	isConnected, isLoggedIn, err := handler.Service.GetStatus(c.UserContext(), deviceID)
	utils.PanicIfNeeded(err)

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "Device status",
		Results: map[string]any{
			"device_id":    deviceID,
			"is_connected": isConnected,
			"is_logged_in": isLoggedIn,
		},
	})
}

// updateDeviceWebhookRequest is the body of PUT /devices/:device_id/webhook.
// WebhookSecret is a raw JSON value so the three intent forms the route
// accepts can be told apart:
//   - field omitted or ""            → fall back to the env secret
//     (devices.webhook_secret stored empty, so webhook signing uses
//     config.WhatsappWebhookSecret)
//   - explicit null or the string
//     "clear"                         → clear the per-device override
//     (stored empty; same effective secret as env fallback, recorded as an
//     explicit clear in the audit diff)
//   - any other string                → set the per-device override
type updateDeviceWebhookRequest struct {
	WebhookURL                *string         `json:"webhook_url"`
	WebhookEvents             *string         `json:"webhook_events"`
	WebhookSecret             json.RawMessage `json:"webhook_secret"`
	WebhookInsecureSkipVerify *bool           `json:"webhook_insecure_skip_verify"`
}

// UpdateDeviceWebhookConfig handles PUT /devices/:device_id/webhook
// (RET-819-H-FU2). It replaces the device's webhook configuration through the
// existing usecase write path and answers with the device record — the secret
// value itself never appears in the response, its sha10 fingerprint at most.
// Every successful write is audited with device_id, masked jid, the fields
// changed, and the secret fingerprint.
func (handler *Device) UpdateDeviceWebhookConfig(c *fiber.Ctx) error {
	deviceID := strings.TrimSpace(c.Params("device_id"))
	if deviceID == "" {
		return badRequestResponse(c, "device_id is required")
	}

	var req updateDeviceWebhookRequest
	if len(c.Body()) > 0 {
		if err := c.BodyParser(&req); err != nil {
			return badRequestResponse(c, "Invalid request body")
		}
	}

	webhook, err := buildDeviceWebhookConfig(&req)
	if err != nil {
		return badRequestResponse(c, err.Error())
	}

	// Snapshot the stored config first so the audit line can name exactly
	// which fields this write changed.
	before, _ := handler.Service.GetDeviceWebhookConfig(c.UserContext(), deviceID)

	err = handler.Service.SetDeviceWebhookConfig(c.UserContext(), deviceID, webhook)
	utils.PanicIfNeeded(err)

	after, _ := handler.Service.GetDeviceWebhookConfig(c.UserContext(), deviceID)
	if after == nil {
		after = webhook
	}

	device, err := handler.Service.GetDevice(c.UserContext(), deviceID)
	utils.PanicIfNeeded(err)

	audit.LogWebhookConfigWrite(audit.SourceRoute, deviceID, device.JID, before, after)

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "Device webhook config updated",
		Results: map[string]any{
			"id":                           device.ID,
			"display_name":                 device.DisplayName,
			"jid":                          device.JID,
			"state":                        device.State,
			"webhook_url":                  webhookURLValue(after),
			"webhook_events":               after.WebhookEvents,
			"webhook_insecure_skip_verify": after.WebhookInsecureSkipVerify,
			"webhook_secret_sha10":         audit.SecretSHA10(after.WebhookSecret),
			"webhook_secret_source":        webhookSecretSource(after.WebhookSecret),
		},
	})
}

// buildDeviceWebhookConfig validates the request and resolves it to the
// config handed to the usecase. webhook_url is required (send "" to clear the
// device override and fall back to the global webhook list); events must be a
// comma-separated list of non-empty tokens.
func buildDeviceWebhookConfig(req *updateDeviceWebhookRequest) (*chatstorage.DeviceWebhookConfig, error) {
	if req.WebhookURL == nil {
		return nil, errors.New("webhook_url is required")
	}
	webhookURL := strings.TrimSpace(*req.WebhookURL)
	if webhookURL != "" {
		parsed, err := url.Parse(webhookURL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return nil, errors.New("webhook_url must be a valid http(s) URL")
		}
	}

	webhookEvents := ""
	if req.WebhookEvents != nil {
		var err error
		webhookEvents, err = normalizeWebhookEvents(*req.WebhookEvents)
		if err != nil {
			return nil, err
		}
	}

	webhookSecret, err := resolveWebhookSecret(req.WebhookSecret)
	if err != nil {
		return nil, err
	}

	config := &chatstorage.DeviceWebhookConfig{
		WebhookURL:    &webhookURL,
		WebhookSecret: webhookSecret,
		WebhookEvents: webhookEvents,
	}
	if req.WebhookInsecureSkipVerify != nil {
		config.WebhookInsecureSkipVerify = *req.WebhookInsecureSkipVerify
	}
	return config, nil
}

// resolveWebhookSecret maps the raw webhook_secret JSON value to the stored
// per-device secret: omitted/"" → "" (env fallback), null/"clear" → ""
// (explicit clear), anything else → that value.
func resolveWebhookSecret(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	trimmed := bytes.TrimSpace(raw)
	if string(trimmed) == "null" {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return "", errors.New("webhook_secret must be a string or null")
	}
	value = strings.TrimSpace(value)
	if value == "" || value == "clear" {
		return "", nil
	}
	return value, nil
}

var webhookEventTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_.\-]+$`)

// normalizeWebhookEvents trims a comma-separated event list and validates each
// token's shape. The forwarder matches device events case-insensitively
// against the forwarded event names, so tokens are kept as sent; there is no
// canonical event registry to validate against.
func normalizeWebhookEvents(raw string) (string, error) {
	tokens := strings.Split(raw, ",")
	cleaned := make([]string, 0, len(tokens))
	for _, token := range tokens {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		if len(token) > 64 || !webhookEventTokenPattern.MatchString(token) {
			return "", fmt.Errorf("invalid webhook event %q", token)
		}
		cleaned = append(cleaned, token)
	}
	if len(cleaned) > 64 {
		return "", errors.New("too many webhook events (max 64)")
	}
	return strings.Join(cleaned, ","), nil
}

func webhookURLValue(config *chatstorage.DeviceWebhookConfig) string {
	if config == nil || config.WebhookURL == nil {
		return ""
	}
	return *config.WebhookURL
}

// webhookSecretSource reports where the effective signing secret comes from:
// the per-device override ("device") or the env key ("env_fallback").
func webhookSecretSource(secret string) string {
	if secret == "" {
		return "env_fallback"
	}
	return "device"
}

func badRequestResponse(c *fiber.Ctx, message string) error {
	return c.Status(fiber.StatusBadRequest).JSON(utils.ResponseData{
		Status:  fiber.StatusBadRequest,
		Code:    "BAD_REQUEST",
		Message: message,
		Results: nil,
	})
}
