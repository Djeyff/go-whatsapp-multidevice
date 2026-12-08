package whatsapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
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
// EVERY connect with reason 405 ("Client outdated") and the auto-reconnect loop
// retries the same stale value forever. Incident 2026-12-07 23:36Z: both fleet
// instances were dark for about nine hours on client version 2.3000.1044834443.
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
)

// waVersionFallbackURL is a variable so tests can point it at a local server.
var waVersionFallbackURL = "https://raw.githubusercontent.com/WhiskeySockets/Baileys/master/packages/baileys/src/Defaults/baileys-version.json"

var (
	waVersionMu         sync.Mutex
	waVersionHTTPClient = &http.Client{Timeout: waVersionFetchTimeout}
	// fetchLiveWAVersion and fetchFallbackWAVersion are variables so tests can replace them.
	fetchLiveWAVersion = func(ctx context.Context) (store.WAVersionContainer, error) {
		latest, err := fetchLatestVersionWith(ctx, waVersionHTTPClient)
		if err != nil {
			return store.WAVersionContainer{}, err
		}
		return *latest, nil
	}
	fetchFallbackWAVersion = fetchProductionFallbackWAVersion
	fallbackVersionRegex   = regexp.MustCompile(`"version"\s*:\s*\[\s*2\s*,\s*3000\s*,\s*(\d+)`)
)

func fetchLatestVersionWith(ctx context.Context, client *http.Client) (*store.WAVersionContainer, error) {
	return whatsmeow.GetLatestVersion(ctx, client)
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
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return store.WAVersionContainer{}, err
	}
	if len(payload.Version) != 3 || payload.Version[0] != 2 {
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

func parseFallbackWAVersion(body string) (store.WAVersionContainer, bool) {
	match := fallbackVersionRegex.FindStringSubmatch(body)
	if len(match) != 2 {
		return store.WAVersionContainer{}, false
	}
	value, err := strconv.ParseUint(match[1], 10, 32)
	if err != nil || value == 0 {
		return store.WAVersionContainer{}, false
	}
	return store.WAVersionContainer{2, 3000, uint32(value)}, true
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
	if source != "keep" {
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

// handleClientOutdated reacts to WhatsApp's 405 "Client outdated": it refreshes the
// advertised client version, tells the session channel, and lets the auto-reconnect
// retry with the fresh value (whatsmeow schedules that retry itself).
func handleClientOutdated(ctx context.Context, instance *DeviceInstance, client *whatsmeow.Client) {
	deviceLabel := ""
	if instance != nil {
		deviceLabel = instance.ID()
	}
	before := store.GetWAVersion().String()
	now := RefreshWAWebVersion(ctx, "client_outdated_405")
	logrus.Errorf("[wa-version] client_outdated_405 device=%s advertised_before=%s advertised_now=%s client_present=%t",
		deviceLabel, before, now.String(), client != nil)
	notifySessionEvent(ctx, instance, "client_outdated", "critical", "connect_failure_client_outdated",
		fmt.Sprintf("WhatsApp rejected the client version (%s); the advertised version is now %s and the next reconnect uses it",
			before, now.String()))
}
