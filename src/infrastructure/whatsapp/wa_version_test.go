package whatsapp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types/events"
)

// withAdvertisedVersion snapshots the process-wide advertised version and the fetch
// functions, and restores them after the test. fetches["live"] == "real" keeps the
// production fetch (it then reads waVersionHTTPClient, which the test may replace).
func withAdvertisedVersion(t *testing.T, start store.WAVersionContainer, fetches map[string]any) {
	t.Helper()
	previousVersion := store.GetWAVersion()
	previousLive, previousFallback := fetchLiveWAVersion, fetchFallbackWAVersion
	previousClient := waVersionHTTPClient
	t.Cleanup(func() {
		store.SetWAVersion(previousVersion)
		fetchLiveWAVersion, fetchFallbackWAVersion = previousLive, previousFallback
		waVersionHTTPClient = previousClient
	})
	store.SetWAVersion(start)
	disabled := func(context.Context) (store.WAVersionContainer, error) {
		return store.WAVersionContainer{}, errors.New("source disabled in test")
	}
	fetchLiveWAVersion, fetchFallbackWAVersion = disabled, disabled
	for name, value := range fetches {
		fn, ok := value.(func(context.Context) (store.WAVersionContainer, error))
		if !ok {
			continue
		}
		if name == "live" {
			fetchLiveWAVersion = fn
		} else {
			fetchFallbackWAVersion = fn
		}
	}
}

func liveFetch(revision uint32) func(context.Context) (store.WAVersionContainer, error) {
	return func(context.Context) (store.WAVersionContainer, error) {
		return store.WAVersionContainer{2, 3000, revision}, nil
	}
}

func TestRefreshWAWebVersionKeepsAdvertisedVersionWhenEverySourceFails(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, nil)
	t.Setenv(waVersionEnvName, "")

	got := RefreshWAWebVersion(context.Background(), "boot")

	if got != stale {
		t.Fatalf("expected the advertised version to stay %s, got %s", stale.String(), got.String())
	}
}

func TestRefreshWAWebVersionUsesLiveSource(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": liveFetch(1057904940)})
	t.Setenv(waVersionEnvName, "")

	got := RefreshWAWebVersion(context.Background(), "boot")

	if got != (store.WAVersionContainer{2, 3000, 1057904940}) || store.GetWAVersion() != got {
		t.Fatalf("expected the live version to be advertised, got %s (store %s)", got.String(), store.GetWAVersion().String())
	}
}

// The production fetch reads the real library parser against a fixed origin, so a
// RoundTripper stands in for web.whatsapp.com and proves the whole live path.
func TestProductionLiveFetchParsesTheWebPage(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, nil)
	t.Setenv(waVersionEnvName, "")
	page := []byte(`window.__webpack_require__.p="./";{"client_revision":1057904940,"hash":"abc"}`)
	waVersionHTTPClient = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(page))), Header: http.Header{}}, nil
	})}
	fetchLiveWAVersion = func(ctx context.Context) (store.WAVersionContainer, error) {
		latest, err := fetchLatestVersionWith(ctx, waVersionHTTPClient)
		if err != nil {
			return store.WAVersionContainer{}, err
		}
		return *latest, nil
	}

	got := RefreshWAWebVersion(context.Background(), "boot")

	if got != (store.WAVersionContainer{2, 3000, 1057904940}) {
		t.Fatalf("the real parser must drive the live source, got %s", got.String())
	}
}

func TestProductionFallbackFetchParsesTheVersionJson(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":[2,3000,1057620564]}`))
	}))
	t.Cleanup(server.Close)
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": liveFetch(0)})
	t.Setenv(waVersionEnvName, "")
	previousURL := waVersionFallbackURL
	waVersionFallbackURL = server.URL
	t.Cleanup(func() { waVersionFallbackURL = previousURL })

	got, err := fetchProductionFallbackWAVersion(context.Background())

	if err != nil || got != (store.WAVersionContainer{2, 3000, 1057620564}) {
		t.Fatalf("expected the fallback JSON to parse, got %s err %v", got.String(), err)
	}
}

func TestRefreshWAWebVersionFallsBackWhenLiveSourceFails(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"fallback": liveFetch(1057620564)})
	t.Setenv(waVersionEnvName, "")

	got := RefreshWAWebVersion(context.Background(), "scheduled")

	if got != (store.WAVersionContainer{2, 3000, 1057620564}) {
		t.Fatalf("expected the fallback version to be advertised, got %s", got.String())
	}
}

func TestRefreshWAWebVersionNeverLowersTheAdvertisedVersion(t *testing.T) {
	current := store.WAVersionContainer{2, 3000, 1057904940}
	withAdvertisedVersion(t, current, map[string]any{"live": liveFetch(1044834443)})
	t.Setenv(waVersionEnvName, "")

	got := RefreshWAWebVersion(context.Background(), "scheduled")

	if got != current {
		t.Fatalf("a fetched value must never lower the advertised version: had %s, got %s", current.String(), got.String())
	}
}

func TestRefreshWAWebVersionEnvOverrideWins(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": liveFetch(1057904940)})
	t.Setenv(waVersionEnvName, "1057800000")

	got := RefreshWAWebVersion(context.Background(), "boot")

	if got != (store.WAVersionContainer{2, 3000, 1057800000}) {
		t.Fatalf("expected the env override to win, got %s", got.String())
	}
}

func TestRefreshWAWebVersionIgnoresMalformedEnvOverride(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, nil)
	t.Setenv(waVersionEnvName, "2.3000.1057904940")

	got := RefreshWAWebVersion(context.Background(), "boot")

	if got != stale {
		t.Fatalf("a malformed override must be ignored, got %s", got.String())
	}
}

func TestParseFallbackWAVersion(t *testing.T) {
	cases := map[string]uint32{
		`{"version":[2,3000,1057620564]}`:    1057620564,
		`{"version": [2, 3000, 1057620564]}`: 1057620564,
	}
	for body, want := range cases {
		got, ok := parseFallbackWAVersion(body)
		if !ok || got[2] != want {
			t.Fatalf("body %s: expected revision %d, got %s ok=%t", body, want, got.String(), ok)
		}
	}
	for _, body := range []string{`{"version":[3,3000,1]}`, `{"version":[2,2999,5]}`, `not json`, `{"version":[2,3000,0]}`} {
		if got, ok := parseFallbackWAVersion(body); ok {
			t.Fatalf("body %s must not parse, got %s", body, got.String())
		}
	}
}

func TestParseWARevision(t *testing.T) {
	if got, err := parseWARevision(" 1057904940 "); err != nil || got != 1057904940 {
		t.Fatalf("expected 1057904940, got %d err %v", got, err)
	}
	for _, raw := range []string{"", "2.3000.1057904940", "abc", "0", "-5", "99999999999"} {
		if _, err := parseWARevision(raw); err == nil {
			t.Fatalf("%q must not parse as a client revision", raw)
		}
	}
}

// The 405 handler must be safe with no instance and no client (nil guards).
func TestHandleClientOutdatedIsNilSafe(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": liveFetch(1057904940)})
	t.Setenv(waVersionEnvName, "")

	handleClientOutdated(context.Background(), nil, nil)

	if store.GetWAVersion() != (store.WAVersionContainer{2, 3000, 1057904940}) {
		t.Fatalf("handler did not refresh the advertised version, got %s", store.GetWAVersion().String())
	}
}

// Wiring proof: the main event switch routes events.ClientOutdated to the guard.
func TestHandlerRoutesClientOutdatedToTheVersionGuard(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": liveFetch(1057904940)})
	t.Setenv(waVersionEnvName, "")
	instance := NewDeviceInstance("ret-wa-version-test@s.whatsapp.net", nil, nil)

	handler(context.Background(), instance, &events.ClientOutdated{})

	if store.GetWAVersion() != (store.WAVersionContainer{2, 3000, 1057904940}) {
		t.Fatalf("the event switch did not reach the version guard, advertised %s", store.GetWAVersion().String())
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
