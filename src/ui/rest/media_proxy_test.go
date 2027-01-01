package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/gofiber/fiber/v2"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func TestDetectPhotoMIME(t *testing.T) {
	for _, tc := range []struct{ data, want string }{
		{"\xff\xd8\xff\xe0", "image/jpeg"},
		{"\x89PNG\r\n\x1a\n", "image/png"},
		{"RIFF\x10\x00\x00\x00WEBPVP8 ", "image/webp"},
		{"GIF89a", "image/gif"},
		{"\x00\x00\x00\x10ftypheic\x00\x00\x00\x00", "image/heic"},
		{"\x00\x00\x00\x10ftypheif\x00\x00\x00\x00", "image/heif"},
		{"\x00\x00\x00\x10ftypmif1\x00\x00\x00\x00", "image/heif"},
		{"\x00\x00\x00\x10ftypmp42\x00\x00\x00\x00", ""},
		{"\x00\x00\x00\x10ftyphei", ""},
		{"<html>not an image</html>", ""},
		{"", ""},
	} {
		if got := detectPhotoMIME([]byte(tc.data)); got != tc.want {
			t.Errorf("detectPhotoMIME(%q) = %q, want %q", tc.data, got, tc.want)
		}
	}
}

type mediaLIDStore struct {
	store.LIDStore
}

func (mediaLIDStore) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	switch lid.String() {
	case "2@lid":
		return types.NewJID("1", types.DefaultUserServer), nil
	case "3@lid":
		return types.NewJID("4", types.DefaultUserServer), nil
	case "5@lid":
		return types.JID{}, errors.New("lookup failed")
	default:
		return types.JID{}, nil
	}
}

func TestMediaChatMatches(t *testing.T) {
	for _, tc := range []struct {
		stored, requested string
		want              bool
	}{
		{"1@s.whatsapp.net", " 1@c.us ", true},
		{"1@c.us", "1@s.whatsapp.net", true},
		{"group@g.us", "group@g.us", true},
		{"group@g.us", "other@g.us", false},
		{"group@g.us", "2@lid", false},
		{"2@lid", "group@g.us", false},
		{"2@lid", "2@lid", true},
		{"2@lid", "3@lid", false},
		{"2@lid", "1@c.us", true},
		{"1@s.whatsapp.net", "2@lid", true},
		{"3@lid", "1@c.us", false},
		{"4@c.us", "2@lid", false},
		{"5@lid", "1@c.us", false},
		{"6@lid", "1@c.us", false},
		{"1@s.whatsapp.net", "2@c.us", false},
		{"2@lid.example", "1@c.us", false},
	} {
		if got := mediaChatMatches(t.Context(), tc.stored, tc.requested, mediaLIDStore{}); got != tc.want {
			t.Errorf("mediaChatMatches(%q, %q) = %v, want %v", tc.stored, tc.requested, got, tc.want)
		}
	}
}

func TestBuildPhotoDownloadable(t *testing.T) {
	for _, tc := range []struct{ directPath, want string }{
		{" /stored.enc ", "/stored.enc"},
		{"", "/photo.enc?token=abc"},
	} {
		msg := &domainChatStorage.Message{
			URL: "https://expired.example/photo.enc?token=abc", DirectPath: tc.directPath,
			MediaKey: []byte{1}, FileSHA256: []byte{2}, FileEncSHA256: []byte{3}, FileLength: 42,
		}
		downloadable, err := buildPhotoDownloadable(msg)
		if err != nil {
			t.Fatal(err)
		}
		image, ok := downloadable.(*waE2E.ImageMessage)
		if !ok {
			t.Fatalf("expected ImageMessage, got %T", downloadable)
		}
		if image.GetURL() != "" || image.GetDirectPath() != tc.want {
			t.Errorf("got URL %q and path %q, want only path %q", image.GetURL(), image.GetDirectPath(), tc.want)
		}
		if !bytes.Equal(image.MediaKey, msg.MediaKey) || !bytes.Equal(image.FileSHA256, msg.FileSHA256) ||
			!bytes.Equal(image.FileEncSHA256, msg.FileEncSHA256) || image.GetFileLength() != msg.FileLength {
			t.Error("image download metadata was not preserved")
		}
	}
}

type mediaStreamRepo struct {
	domainChatStorage.IChatStorageRepository
	owner   string
	lookups []string
	msg     *domainChatStorage.Message
}

func (r *mediaStreamRepo) GetMessageByIDAndDevice(deviceID, messageID string) (*domainChatStorage.Message, error) {
	r.lookups = append(r.lookups, deviceID)
	if deviceID != r.owner || messageID != "msg" {
		return nil, nil
	}
	return r.msg, nil
}

func requestStreamMedia(t *testing.T, device *whatsapp.DeviceInstance, query string) *http.Response {
	t.Helper()
	app := fiber.New()
	app.Get("/media/stream/:message_id", func(c *fiber.Ctx) error {
		c.Locals("device", device)
		return StreamMedia(c)
	})
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/media/stream/msg"+query, nil))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestStreamMediaRejectsConflictingAccounts(t *testing.T) {
	cached := types.NewJID("123", types.DefaultUserServer)
	current := types.NewJID("456", types.DefaultUserServer)
	current.Device = 7
	client := &whatsmeow.Client{Store: &store.Device{ID: &cached}}
	repo := &mediaStreamRepo{}
	device := whatsapp.NewDeviceInstance("dev", client, repo)
	client.Store.ID = &current

	resp := requestStreamMedia(t, device, "")
	defer resp.Body.Close()
	if len(repo.lookups) != 0 {
		t.Errorf("unexpected storage lookups: %q", repo.lookups)
	}
	var body struct{ Code, Message string }
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || body.Code != "DEVICE_IDENTITY_MISMATCH" || body.Message != "device identity mismatch" {
		t.Errorf("unexpected mismatch response: %d %+v", resp.StatusCode, body)
	}
}

func TestStreamMediaHistoricalADKey(t *testing.T) {
	const uuid = "d465d21b-2e88-4aeb-856a-d58f38ff48c7"
	const adJID = "18092044903:20@s.whatsapp.net"
	cached := types.NewJID("18092044903", types.DefaultUserServer)
	current := cached
	current.Device = 20
	want := []string{"18092044903@s.whatsapp.net", adJID, uuid}
	for _, tc := range []struct {
		kind   string
		status int
	}{
		{"audio", 400},
		{"image", 404},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			client := &whatsmeow.Client{Store: &store.Device{ID: &cached}}
			repo := &mediaStreamRepo{owner: adJID, msg: &domainChatStorage.Message{MediaType: tc.kind}}
			device := whatsapp.NewDeviceInstance(" "+uuid+" ", client, repo)
			client.Store.ID = &current
			ids, err := mediaDeviceIDs(device, client)
			if err != nil || !slices.Equal(ids, want) {
				t.Fatalf("device IDs = %q, err = %v, want %q", ids, err, want)
			}

			// The AD row lacks download metadata: NO_MEDIA proves it was found without a network call.
			resp := requestStreamMedia(t, device, "?kind="+tc.kind)
			assertMediaStreamError(t, resp, tc.status, "NO_MEDIA")
			if !slices.Equal(repo.lookups, want[:2]) {
				t.Errorf("device lookups = %q, want %q", repo.lookups, want[:2])
			}
		})
	}
}

func TestStreamMediaDeviceAndKind(t *testing.T) {
	jid := types.NewJID("123", types.DefaultUserServer)
	first := []string{jid.String()}
	fallback := []string{jid.String(), "dev"}
	photo := &domainChatStorage.Message{MediaType: "image", ChatJID: "2@lid"}
	audio := &domainChatStorage.Message{MediaType: "audio"}
	for _, tc := range []struct {
		query, owner string
		msg          *domainChatStorage.Message
		lookups      []string
		status       int
		code         string
	}{
		{"", "dev", audio, []string{"dev"}, 400, "NO_MEDIA"},
		{"?kind=audio", "dev", audio, fallback, 400, "NO_MEDIA"},
		{"?kind=audio", "other", audio, fallback, 404, "NOT_FOUND"},
		{"?kind=%20IMAGE%20", jid.String(), audio, first, 400, "NOT_IMAGE"},
		{"?kind=image", "dev", photo, fallback, 404, "NO_MEDIA"},
		{"?kind=image", "other", photo, fallback, 404, "NOT_FOUND"},
		{"?kind=image&chat=1@c.us", jid.String(), photo, first, 404, "NO_MEDIA"},
		{"?kind=image&chat=4@c.us", jid.String(), photo, first, 404, "NOT_FOUND"},
	} {
		repo := &mediaStreamRepo{owner: tc.owner, msg: tc.msg}
		client := &whatsmeow.Client{}
		if tc.query != "" {
			client.Store = &store.Device{ID: &jid, LIDs: mediaLIDStore{}}
		}
		device := whatsapp.NewDeviceInstance("dev", client, repo)
		resp := requestStreamMedia(t, device, tc.query)
		assertMediaStreamError(t, resp, tc.status, tc.code)
		if !slices.Equal(repo.lookups, tc.lookups) {
			t.Errorf("query %q, owner %q: device lookups = %q, want %q", tc.query, tc.owner, repo.lookups, tc.lookups)
		}
	}
}

func TestStreamPhoto(t *testing.T) {
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0}
	for _, tc := range []struct {
		name   string
		modify func(*domainChatStorage.Message)
		data   []byte
		err    error
		status int
		code   string
	}{
		{"chat mismatch", func(m *domainChatStorage.Message) { m.ChatJID = "2@c.us" }, nil, nil, 404, "NOT_FOUND"},
		{"missing key", func(m *domainChatStorage.Message) { m.MediaKey = nil }, nil, nil, 404, "NO_MEDIA"},
		{"missing path", func(m *domainChatStorage.Message) { m.DirectPath = "" }, nil, nil, 404, "NO_MEDIA"},
		{"declared too large", func(m *domainChatStorage.Message) { m.FileLength++ }, nil, nil, 413, "TOO_LARGE"},
		{"expired", nil, nil, fmt.Errorf("download: %w", whatsmeow.ErrMediaDownloadFailedWith404), 410, "MEDIA_EXPIRED"},
		{"gone", nil, nil, whatsmeow.ErrMediaDownloadFailedWith410, 410, "MEDIA_EXPIRED"},
		{"other failure", nil, nil, errors.New("network error"), 500, "DOWNLOAD_ERROR"},
		{"empty", nil, nil, nil, 404, "NO_MEDIA"},
		{"actual too large", nil, make([]byte, maxPhotoStreamBytes+1), nil, 413, "TOO_LARGE"},
		{"not an image", nil, []byte("<html>"), nil, 415, "UNSUPPORTED_MEDIA_TYPE"},
		{"inline photo", nil, jpeg, nil, 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := &domainChatStorage.Message{
				MediaType: "image", ChatJID: "1@s.whatsapp.net", DirectPath: "/photo.enc",
				MediaKey: []byte{1}, FileLength: maxPhotoStreamBytes,
			}
			if tc.modify != nil {
				tc.modify(msg)
			}
			called := false
			app := fiber.New()
			app.Get("/", func(c *fiber.Ctx) error {
				return streamPhoto(c, msg, nil, func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error) {
					called = true
					return tc.data, tc.err
				})
			})
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/?chat=1@c.us", nil))
			if err != nil {
				t.Fatal(err)
			}
			if called != (tc.modify == nil) {
				t.Errorf("unexpected download invocation: called=%v", called)
			}
			if tc.status != 200 {
				assertMediaStreamError(t, resp, tc.status, tc.code)
				return
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != 200 || !bytes.Equal(body, jpeg) {
				t.Fatalf("status=%d body=%q err=%v", resp.StatusCode, body, err)
			}
			for header, want := range map[string]string{
				"Content-Type": "image/jpeg", "Content-Disposition": "inline",
				"Cache-Control": "private, no-store, max-age=0", "Pragma": "no-cache",
				"X-Content-Type-Options": "nosniff",
			} {
				if got := resp.Header.Get(header); got != want {
					t.Errorf("%s = %q, want %q", header, got, want)
				}
			}
		})
	}
}

func assertMediaStreamError(t *testing.T, resp *http.Response, status int, code string) {
	t.Helper()
	defer resp.Body.Close()
	var body struct{ Code string }
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != status || body.Code != code {
		t.Errorf("got %d %q, want %d %q", resp.StatusCode, body.Code, status, code)
	}
}
