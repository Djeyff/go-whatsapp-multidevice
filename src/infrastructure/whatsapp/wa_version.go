package whatsapp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
)

// WhatsApp raises the minimum accepted WhatsApp Web client version without notice.
// whatsmeow advertises store.GetWAVersion() in every handshake; a stale value fails
// EVERY connect with reason 405 ("Client outdated"). whatsmeow does not reconnect by
// itself after a 405 (it marks the disconnect as expected and only emits
// events.ClientOutdated), so the host's 5-minute reconnect loop
// (ui/rest/helpers.SetAutoReconnectChecking) dialed again with the same stale value.
// Incident 2026-12-07 23:36Z: both fleet instances were dark for about nine hours on
// client version 2.3000.1044834443.
//
// This guard keeps the advertised version current:
//  1. at process start, before the first client connects (StartWAVersionGuard);
//  2. whenever WhatsApp answers 405 (events.ClientOutdated);
//  3. every waVersionRefreshEvery as a background tick.
//
// Sources, in order: the WA_WEB_CLIENT_REVISION environment variable (manual
// lever, the client revision number only), the live web.whatsapp.com page
// (whatsmeow.GetLatestVersion), then a public fallback JSON. A fetched value
// never lowers the advertised version.
const (
	waVersionEnvName      = "WA_WEB_CLIENT_REVISION"
	waVersionRefreshEvery = 6 * time.Hour
	waVersionFetchTimeout = 8 * time.Second
	// waVersionMaxLiveBodyBytes bounds the web.whatsapp.com page read into memory.
	// The page measured about 1.2 MiB in December 2026 with the version number about
	// 56 KiB in, so a larger page still parses from its first bytes.
	waVersionMaxLiveBodyBytes int64 = 4 << 20
	// waVersionMaxFallbackBodyBytes bounds the fallback source: a one-line JSON document.
	waVersionMaxFallbackBodyBytes int64 = 64 << 10
)

// waVersionFallbackURL is a variable so tests can point it at a local server.
var waVersionFallbackURL = "https://raw.githubusercontent.com/WhiskeySockets/Baileys/master/packages/baileys/src/Defaults/baileys-version.json"

var (
	waVersionMu         sync.Mutex
	waVersionHTTPClient = &http.Client{Timeout: waVersionFetchTimeout}
	// fetchLiveWAVersion and fetchFallbackWAVersion are variables so tests can replace
	// them. The production sources are the named fetchProduction* functions.
	fetchLiveWAVersion     = fetchProductionLiveWAVersion
	fetchFallbackWAVersion = fetchProductionFallbackWAVersion
	// reconnectAfterClientOutdated reconnects one device's client so its next handshake
	// advertises the version now in effect. It is a variable so tests can observe the
	// call instead of opening a socket.
	reconnectAfterClientOutdated = reconnectClient
)

func fetchProductionLiveWAVersion(ctx context.Context) (store.WAVersionContainer, error) {
	// whatsmeow reads the whole response body; the capped client bounds that read.
	latest, err := whatsmeow.GetLatestVersion(ctx, withCappedResponseBody(waVersionHTTPClient, waVersionMaxLiveBodyBytes))
	if err != nil {
		return store.WAVersionContainer{}, err
	}
	return *latest, nil
}

// withCappedResponseBody returns a client whose every response body ends at maxBytes,
// so a misbehaving source cannot stream an unbounded body into memory. The given
// client is read, never mutated.
func withCappedResponseBody(client *http.Client, maxBytes int64) *http.Client {
	base := client
	if base == nil {
		base = http.DefaultClient
	}
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &http.Client{
		Transport:     cappedBodyTransport{base: transport, maxBytes: maxBytes},
		CheckRedirect: base.CheckRedirect,
		Jar:           base.Jar,
		Timeout:       base.Timeout,
	}
}

type cappedBodyTransport struct {
	base     http.RoundTripper
	maxBytes int64
}

func (t cappedBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = cappedBody{Reader: io.LimitReader(resp.Body, t.maxBytes), Closer: resp.Body}
	return resp, nil
}

type cappedBody struct {
	io.Reader
	io.Closer
}

func fetchProductionFallbackWAVersion(ctx context.Context) (store.WAVersionContainer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, waVersionFallbackURL, nil)
	if err != nil {
		return store.WAVersionContainer{}, err
	}
	req.Header.Set("User-Agent", "retena-gowa-wa-version-guard")
	resp, err := (&http.Client{Timeout: waVersionFetchTimeout}).Do(req)
	if err != nil {
		return store.WAVersionContainer{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return store.WAVersionContainer{}, fmt.Errorf("fallback version source answered %d", resp.StatusCode)
	}
	var payload struct {
		Version []uint32 `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, waVersionMaxFallbackBodyBytes)).Decode(&payload); err != nil {
		return store.WAVersionContainer{}, err
	}
	if len(payload.Version) != 3 || payload.Version[0] != 2 || payload.Version[2] == 0 {
		return store.WAVersionContainer{}, fmt.Errorf("unexpected fallback version %v", payload.Version)
	}
	return store.WAVersionContainer{payload.Version[0], payload.Version[1], payload.Version[2]}, nil
}

// parseWARevision accepts the WhatsApp Web client revision number on its own (digits only).
func parseWARevision(raw string) (uint32, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return 0, fmt.Errorf("empty client revision")
	}
	value, err := strconv.ParseUint(cleaned, 10, 32)
	if err != nil || value == 0 {
		return 0, fmt.Errorf("%q is not a client revision number", raw)
	}
	return uint32(value), nil
}

// RefreshWAWebVersion updates the WhatsApp Web client version whatsmeow advertises in
// the handshake and returns the version now in effect. why names the trigger in the
// log line (boot, client_outdated_405, scheduled). The previous version stays in
// effect when no source yields a newer one.
func RefreshWAWebVersion(ctx context.Context, why string) store.WAVersionContainer {
	waVersionMu.Lock()
	defer waVersionMu.Unlock()

	before := store.GetWAVersion()
	candidate, source := before, "keep"
	if raw := os.Getenv(waVersionEnvName); strings.TrimSpace(raw) != "" {
		if revision, err := parseWARevision(raw); err == nil {
			candidate, source = store.WAVersionContainer{2, 3000, revision}, "env"
		} else {
			logrus.Warnf("[wa-version] %s: %s=%q is not a client revision number; ignored", why, waVersionEnvName, raw)
		}
	}
	if source == "keep" {
		if fetched, err := fetchLiveWAVersion(ctx); err == nil {
			candidate, source = fetched, "live"
		} else {
			logrus.Warnf("[wa-version] %s: live version fetch failed: %v", why, err)
		}
	}
	if source == "keep" {
		if fetched, err := fetchFallbackWAVersion(ctx); err == nil {
			candidate, source = fetched, "fallback"
		} else {
			logrus.Warnf("[wa-version] %s: fallback version fetch failed: %v", why, err)
		}
	}
	if source != "keep" && (candidate[0] != before[0] || candidate[1] != before[1] || candidate[2] < before[2]) {
		logrus.Errorf("[wa-version] %s: fetched %s is not newer than the advertised %s; keeping the advertised version",
			why, candidate.String(), before.String())
		candidate, source = before, "keep"
	}
	if source != "keep" && candidate != before {
		// whatsmeow's store variable is unsynchronized, so write only on a real change:
		// a tick that re-confirms the advertised version must not touch it.
		store.SetWAVersion(candidate)
	}
	level := logrus.InfoLevel
	if why == "client_outdated_405" {
		level = logrus.ErrorLevel
	}
	logrus.StandardLogger().Logf(level, "[wa-version] %s advertised_before=%s advertised_now=%s source=%s",
		why, before.String(), store.GetWAVersion().String(), source)
	return store.GetWAVersion()
}

// StartWAVersionGuard refreshes the advertised version once before the first client
// connects, then on a ticker until ctx is done.
func StartWAVersionGuard(ctx context.Context) {
	RefreshWAWebVersion(ctx, "boot")
	go func() {
		ticker := time.NewTicker(waVersionRefreshEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				RefreshWAWebVersion(ctx, "scheduled")
			}
		}
	}()
}

// reconnectClient is the existing reconnect sequence for one device (the same
// disconnect-then-connect the app reconnect endpoint performs): the old socket is
// dropped even if the server has not closed it yet, and the connect clears the
// "expected disconnect" mark a 405 left behind so automatic reconnects work again.
func reconnectClient(client *whatsmeow.Client) error {
	client.Disconnect()
	return client.Connect()
}

// handleClientOutdated reacts to WhatsApp's 405 "Client outdated".
//
// whatsmeow does NOT schedule a retry after a 405: handleConnectFailure marks the
// disconnect as expected (connectionevents.go, expectDisconnect) and only emits
// events.ClientOutdated; onDisconnect then skips the automatic reconnect. Left alone,
// the device stays down until the 5-minute loop in ui/rest/helpers.SetAutoReconnectChecking
// dials again.
//
// This handler refreshes the advertised version and, when a version the device has not
// retried yet is in effect, reconnects the device right away. The retry is decided per
// device, not per refresh: in a burst (WhatsApp drops every session at once) the first
// handler refreshes the shared version, so later handlers see nothing "new" although
// the version their handshake advertised was the rejected one. The same version is
// never retried immediately twice, so a value WhatsApp still rejects costs one retry
// per device and cannot become a loop; the 5-minute loop remains the fallback.
func handleClientOutdated(ctx context.Context, instance *DeviceInstance, client *whatsmeow.Client) {
	deviceLabel := ""
	if instance != nil {
		deviceLabel = instance.ID()
	}
	before := store.GetWAVersion().String()
	now := RefreshWAWebVersion(ctx, "client_outdated_405")
	reconnected, reconnectErr := false, error(nil)
	if instance != nil && client != nil && instance.claimClientOutdatedRetry(now) {
		reconnected = true
		reconnectErr = reconnectAfterClientOutdated(client)
	}
	logrus.Errorf("[wa-version] client_outdated_405 device=%s advertised_before=%s advertised_now=%s client_present=%t reconnected=%t reconnect_err=%v",
		deviceLabel, before, now.String(), client != nil, reconnected, reconnectErr)
	outcome := "the next reconnect uses it"
	severity := "critical"
	switch {
	case reconnected && reconnectErr != nil:
		outcome = "the immediate reconnect failed, the 5-minute reconnect loop retries with it"
	case reconnected:
		outcome = "the device was reconnected with it right away"
		severity = "warn"
	}
	notifySessionEvent(ctx, instance, "client_outdated", severity, "connect_failure_client_outdated",
		fmt.Sprintf("WhatsApp rejected the client version (%s); the advertised version is now %s and %s",
			before, now.String(), outcome))
}
