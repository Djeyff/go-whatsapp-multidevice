package rest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/gofiber/fiber/v2"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const maxPhotoStreamBytes = 10 * 1024 * 1024

// Historical rows may use the full AD JID or UUID, but never mix accounts.
func mediaDeviceIDs(device *whatsapp.DeviceInstance, client *whatsmeow.Client) ([]string, error) {
	cachedJID := strings.TrimSpace(device.JID())
	cachedAccount := cachedJID
	if jid, err := types.ParseJID(cachedJID); err == nil {
		cachedAccount = jid.ToNonAD().String()
	}

	var storeAccount, storeJID string
	if client != nil && client.Store != nil && client.Store.ID != nil {
		jid := *client.Store.ID
		storeAccount = strings.TrimSpace(jid.ToNonAD().String())
		storeJID = strings.TrimSpace(jid.String())
	}
	if cachedJID != "" && storeJID != "" && cachedAccount != storeAccount {
		return nil, errors.New("device identity mismatch")
	}

	ids := make([]string, 0, 4)
	for _, id := range []string{cachedJID, storeAccount, storeJID, strings.TrimSpace(device.ID())} {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// StreamMedia serves voice notes (default) or ?kind=image directly from memory.
func StreamMedia(c *fiber.Ctx) error {
	kind := strings.ToLower(strings.TrimSpace(c.Query("kind")))
	messageID := c.Params("message_id")
	if messageID == "" {
		return c.Status(400).JSON(fiber.Map{"code": "BAD_REQUEST", "message": "message_id required"})
	}

	device, ok := c.Locals("device").(*whatsapp.DeviceInstance)
	if !ok || device == nil {
		return c.Status(503).JSON(fiber.Map{"code": "NO_DEVICE", "message": "no device available"})
	}

	client := device.GetClient()
	if client == nil {
		return c.Status(503).JSON(fiber.Map{"code": "NO_CLIENT", "message": "WhatsApp client not connected"})
	}

	deviceIDs, err := mediaDeviceIDs(device, client)
	if err != nil {
		return c.Status(503).JSON(fiber.Map{"code": "DEVICE_IDENTITY_MISMATCH", "message": err.Error()})
	}
	if len(deviceIDs) == 0 {
		return c.Status(503).JSON(fiber.Map{"code": "NO_DEVICE", "message": "no device available"})
	}

	chatStorage := device.GetChatStorage()
	if chatStorage == nil {
		return c.Status(503).JSON(fiber.Map{"code": "NO_STORAGE", "message": "chat storage not available"})
	}
	var msg *domainChatStorage.Message
	for _, deviceID := range deviceIDs {
		candidate, err := chatStorage.GetMessageByIDAndDevice(deviceID, messageID)
		if err == nil && candidate != nil {
			msg = candidate
			break
		}
	}
	if msg == nil {
		return c.Status(404).JSON(fiber.Map{"code": "NOT_FOUND", "message": fmt.Sprintf("message %s not found", messageID)})
	}

	if kind == "image" {
		var resolver mediaLIDResolver
		if client.Store != nil {
			resolver = client.Store.LIDs
		}
		return streamPhoto(c, msg, resolver, client.Download)
	}

	if (msg.URL == "" && msg.DirectPath == "") || len(msg.MediaKey) == 0 {
		return c.Status(400).JSON(fiber.Map{"code": "NO_MEDIA", "message": "message has no downloadable media"})
	}

	downloadURL := msg.URL
	if msg.DirectPath != "" {
		// WhatsApp CDN URLs can expire. Prefer direct_path when preserved so whatsmeow
		// can refresh media hosts instead of replaying a stale URL.
		downloadURL = ""
	}

	// Build AudioMessage for whatsmeow Download (works for voice notes / ptt)
	downloadable := &waE2E.AudioMessage{
		URL:           proto.String(downloadURL),
		DirectPath:    proto.String(msg.DirectPath),
		MediaKey:      msg.MediaKey,
		FileEncSHA256: msg.FileEncSHA256,
		FileSHA256:    msg.FileSHA256,
		FileLength:    proto.Uint64(msg.FileLength),
		Mimetype:      proto.String("audio/ogg; codecs=opus"),
	}

	// Download in memory — no disk write
	data, err := client.Download(c.UserContext(), downloadable)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"code": "DOWNLOAD_ERROR", "message": err.Error()})
	}

	c.Set("Content-Type", "audio/ogg; codecs=opus")
	c.Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s.ogg"`, messageID))
	return c.Send(data)
}

type mediaLIDResolver interface {
	GetPNForLID(context.Context, types.JID) (types.JID, error)
}

func streamPhoto(c *fiber.Ctx, msg *domainChatStorage.Message, resolver mediaLIDResolver, download func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error)) error {
	if msg.MediaType != "image" {
		return c.Status(400).JSON(fiber.Map{"code": "NOT_IMAGE", "message": "message is not an image"})
	}
	if chat := c.Query("chat"); chat != "" && !mediaChatMatches(c.UserContext(), msg.ChatJID, chat, resolver) {
		return c.Status(404).JSON(fiber.Map{"code": "NOT_FOUND"})
	}
	if (msg.URL == "" && msg.DirectPath == "") || len(msg.MediaKey) == 0 {
		return c.Status(404).JSON(fiber.Map{"code": "NO_MEDIA", "message": "message has no downloadable media"})
	}
	if msg.FileLength > maxPhotoStreamBytes {
		return c.Status(413).JSON(fiber.Map{"code": "TOO_LARGE"})
	}

	downloadable, err := buildPhotoDownloadable(msg)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"code": "DOWNLOAD_ERROR"})
	}
	data, err := download(c.UserContext(), downloadable)
	if isExpiredMediaError(err) {
		return c.Status(410).JSON(fiber.Map{"code": "MEDIA_EXPIRED", "message": "media is no longer available on WhatsApp"})
	}
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"code": "DOWNLOAD_ERROR"})
	}
	if len(data) == 0 {
		return c.Status(404).JSON(fiber.Map{"code": "NO_MEDIA", "message": "message has no downloadable media"})
	}
	if len(data) > maxPhotoStreamBytes {
		return c.Status(413).JSON(fiber.Map{"code": "TOO_LARGE"})
	}
	mime := detectPhotoMIME(data)
	if mime == "" {
		return c.Status(415).JSON(fiber.Map{"code": "UNSUPPORTED_MEDIA_TYPE"})
	}

	c.Set("Content-Type", mime)
	c.Set("Cache-Control", "private, no-store, max-age=0")
	c.Set("Pragma", "no-cache")
	c.Set("X-Content-Type-Options", "nosniff")
	c.Set("Content-Disposition", "inline")
	return c.Send(data)
}

func normalizeMediaChat(jid string) string {
	jid = strings.TrimSpace(jid)
	if user, ok := strings.CutSuffix(jid, "@c.us"); ok {
		return user + "@s.whatsapp.net"
	}
	return jid
}

func mediaChatMatches(ctx context.Context, stored, requested string, resolver mediaLIDResolver) bool {
	stored = normalizeMediaChat(stored)
	requested = normalizeMediaChat(requested)
	if stored == requested {
		return true
	}

	// Only a LID/phone pair may match across different JIDs, never a group.
	lid, phone := stored, requested
	if strings.HasSuffix(requested, "@lid") {
		lid, phone = requested, stored
	}
	if resolver == nil || !strings.HasSuffix(lid, "@lid") || !strings.HasSuffix(phone, "@s.whatsapp.net") {
		return false
	}
	jid, err := types.ParseJID(lid)
	if err != nil || jid.User == "" || jid.String() != lid {
		return false
	}
	pn, err := resolver.GetPNForLID(ctx, jid)
	return err == nil && pn.User != "" && pn.String() == phone
}

func buildPhotoDownloadable(msg *domainChatStorage.Message) (whatsmeow.DownloadableMessage, error) {
	directPath := utils.ResolveMediaDirectPath(msg.DirectPath, msg.URL)
	downloadURL := msg.URL
	if directPath != "" {
		// Let whatsmeow refresh the CDN host instead of replaying an expired URL.
		downloadURL = ""
	}
	return utils.BuildDownloadableMessage("image", downloadURL, directPath, msg.Filename,
		msg.MediaKey, msg.FileSHA256, msg.FileEncSHA256, msg.FileLength)
}

func isExpiredMediaError(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

func detectPhotoMIME(data []byte) string {
	switch mime := http.DetectContentType(data); mime {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
		return mime
	}
	// DetectContentType does not recognize HEIC/HEIF ISO-BMFF major brands.
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		switch string(data[8:12]) {
		case "heic", "heix", "hevc", "hevx":
			return "image/heic"
		case "heif", "mif1", "msf1":
			return "image/heif"
		}
	}
	return ""
}
