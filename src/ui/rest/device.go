package rest

import (
	"errors"
	"net/url"
	"regexp"
	"strings"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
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
	// Webhook configuration writes are reachable only behind the global basic
	// auth middleware in cmd/rest.go, like every other device route here.
	app.Put("/devices/:device_id/webhook", rest.UpdateDeviceWebhook)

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

// webhookEventNamePattern bounds accepted webhook event names to the dot/dash/
// underscore identifiers the forwarder understands.
var webhookEventNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// normalizeWebhookEvents trims, validates and de-duplicates the requested event
// list while preserving first-seen order.
func normalizeWebhookEvents(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("events must be a non-empty list of event names")
	}
	seen := make(map[string]struct{}, len(raw))
	events := make([]string, 0, len(raw))
	for _, candidate := range raw {
		event := strings.TrimSpace(candidate)
		if event == "" {
			continue
		}
		if !webhookEventNamePattern.MatchString(event) {
			return nil, errors.New("events must contain only letters, digits, '.', '_' or '-'")
		}
		key := strings.ToLower(event)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		events = append(events, event)
	}
	if len(events) == 0 {
		return nil, errors.New("events must be a non-empty list of event names")
	}
	return events, nil
}

func webhookConfigErrorResponse(c *fiber.Ctx, err error) error {
	status := fiber.StatusInternalServerError
	code := "DEVICE_WEBHOOK_ERROR"
	if errors.Is(err, pkgError.ErrDeviceNotFound) {
		status = fiber.StatusNotFound
		code = "DEVICE_NOT_FOUND"
	}
	return c.Status(status).JSON(utils.ResponseData{
		Status:  status,
		Code:    code,
		Message: err.Error(),
		Results: nil,
	})
}

// UpdateDeviceWebhook replaces the per-device webhook configuration.
//
// Body: {"url": string, "events": [string], "secret": string?,
// "insecure_skip_verify": bool?}. A missing/empty secret clears the per-device
// override, so signing falls back to the WHATSAPP_WEBHOOK_SECRET env value.
// The response never carries the secret, only its sha10.
func (handler *Device) UpdateDeviceWebhook(c *fiber.Ctx) error {
	deviceID := strings.TrimSpace(c.Params("device_id"))
	if deviceID == "" {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ResponseData{
			Status:  fiber.StatusBadRequest,
			Code:    "BAD_REQUEST",
			Message: "device_id is required",
			Results: nil,
		})
	}

	var req struct {
		URL                string   `json:"url"`
		Events             []string `json:"events"`
		Secret             *string  `json:"secret"`
		InsecureSkipVerify *bool    `json:"insecure_skip_verify"`
	}
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ResponseData{
			Status:  fiber.StatusBadRequest,
			Code:    "BAD_REQUEST",
			Message: "Invalid request body",
			Results: nil,
		})
	}

	webhookURL := strings.TrimSpace(req.URL)
	if webhookURL == "" {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ResponseData{
			Status:  fiber.StatusBadRequest,
			Code:    "BAD_REQUEST",
			Message: "url is required",
			Results: nil,
		})
	}
	parsedURL, err := url.Parse(webhookURL)
	if err != nil || parsedURL.Host == "" || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ResponseData{
			Status:  fiber.StatusBadRequest,
			Code:    "BAD_REQUEST",
			Message: "url must be an absolute http(s) URL",
			Results: nil,
		})
	}

	events, err := normalizeWebhookEvents(req.Events)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ResponseData{
			Status:  fiber.StatusBadRequest,
			Code:    "BAD_REQUEST",
			Message: err.Error(),
			Results: nil,
		})
	}

	if _, err := handler.Service.GetDevice(c.UserContext(), deviceID); err != nil {
		return webhookConfigErrorResponse(c, err)
	}

	// Omitting the secret or sending "" clears the per-device override.
	secret := ""
	if req.Secret != nil {
		secret = *req.Secret
	}
	insecureSkipVerify := false
	if req.InsecureSkipVerify != nil {
		insecureSkipVerify = *req.InsecureSkipVerify
	} else if current, err := handler.Service.GetDeviceWebhookConfig(c.UserContext(), deviceID); err == nil && current != nil {
		insecureSkipVerify = current.WebhookInsecureSkipVerify
	}

	config := &chatstorage.DeviceWebhookConfig{
		WebhookURL:                &webhookURL,
		WebhookSecret:             secret,
		WebhookEvents:             strings.Join(events, ","),
		WebhookInsecureSkipVerify: insecureSkipVerify,
	}
	if err := handler.Service.SetDeviceWebhookConfig(c.UserContext(), deviceID, config); err != nil {
		return webhookConfigErrorResponse(c, err)
	}

	device, err := handler.Service.GetDevice(c.UserContext(), deviceID)
	if err != nil {
		return webhookConfigErrorResponse(c, err)
	}
	stored, err := handler.Service.GetDeviceWebhookConfig(c.UserContext(), deviceID)
	if err != nil {
		return webhookConfigErrorResponse(c, err)
	}
	storedEvents := []string{}
	storedURL := ""
	storedInsecure := false
	storedSecret := ""
	if stored != nil {
		if stored.WebhookEvents != "" {
			storedEvents = strings.Split(stored.WebhookEvents, ",")
		}
		if stored.WebhookURL != nil {
			storedURL = *stored.WebhookURL
		}
		storedInsecure = stored.WebhookInsecureSkipVerify
		storedSecret = stored.WebhookSecret
	}

	result := map[string]any{
		"id":                           device.ID,
		"display_name":                 device.DisplayName,
		"jid":                          device.JID,
		"state":                        device.State,
		"created_at":                   device.CreatedAt,
		"webhook_url":                  storedURL,
		"webhook_events":               storedEvents,
		"webhook_insecure_skip_verify": storedInsecure,
		"webhook_secret_set":           strings.TrimSpace(storedSecret) != "",
		"webhook_secret_sha10":         utils.SecretSHA10(storedSecret),
	}

	return c.JSON(utils.ResponseData{
		Status:  200,
		Code:    "SUCCESS",
		Message: "Device webhook config updated",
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
