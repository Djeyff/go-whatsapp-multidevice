package whatsapp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types/events"
)

// withAdvertisedVersion snapshots the process-wide advertised version, the fetch
// functions and the reconnect action, and restores them after the test.
// fetches["live"] == "real" keeps the production live fetch (it then reads
// waVersionHTTPClient, which the test may replace); any other func value replaces a
// source, and a source named neither way is disabled.
func withAdvertisedVersion(t *testing.T, start store.WAVersionContainer, fetches map[string]any) {
	t.Helper()
	previousVersion := store.GetWAVersion()
	previousLive, previousFallback := fetchLiveWAVersion, fetchFallbackWAVersion
	previousClient := waVersionHTTPClient
	previousReconnect := reconnectAfterClientOutdated
	t.Cleanup(func() {
		store.SetWAVersion(previousVersion)
		fetchLiveWAVersion, fetchFallbackWAVersion = previousLive, previousFallback
		waVersionHTTPClient = previousClient
		reconnectAfterClientOutdated = previousReconnect
	})
	store.SetWAVersion(start)
	disabled := func(context.Context) (store.WAVersionContainer, error) {
		return store.WAVersionContainer{}, errors.New("source disabled in test")
	}
	fetchLiveWAVersion, fetchFallbackWAVersion = disabled, disabled
	if fetches["live"] == "real" {
		fetchLiveWAVersion = fetchProductionLiveWAVersion
	}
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

// reconnectRecorder stands in for the real reconnect (which would open a socket).
type reconnectRecorder struct {
	clients []*whatsmeow.Client
	err     error
}

func withRecordedReconnect(t *testing.T) *reconnectRecorder {
	t.Helper()
	rec := &reconnectRecorder{}
	previous := reconnectAfterClientOutdated
	t.Cleanup(func() { reconnectAfterClientOutdated = previous })
	reconnectAfterClientOutdated = func(client *whatsmeow.Client) error {
		rec.clients = append(rec.clients, client)
		return rec.err
	}
	return rec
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

// The production live fetch itself must run: only the HTTP client is injected
// (waVersionHTTPClient), so a broken production fetch cannot hide behind a test copy.
func TestProductionLiveFetchParsesTheWebPage(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": "real"})
	t.Setenv(waVersionEnvName, "")
	if reflect.ValueOf(fetchLiveWAVersion).Pointer() != reflect.ValueOf(fetchProductionLiveWAVersion).Pointer() {
		t.Fatalf(`fetches["live"]="real" must keep the production live fetch`)
	}
	page := []byte(`window.__webpack_require__.p="./";{"client_revision":1057904940,"hash":"abc"}`)
	waVersionHTTPClient = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(page))), Header: http.Header{}}, nil
	})}

	got := RefreshWAWebVersion(context.Background(), "boot")

	if got != (store.WAVersionContainer{2, 3000, 1057904940}) {
		t.Fatalf("the production live fetch must drive the live source, got %s", got.String())
	}
}

// The live page read is capped: a version number past the cap is never parsed, and
// the source is skipped rather than trusted or read without bound.
func TestProductionLiveFetchIgnoresAVersionPastTheBodyCap(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": "real"})
	t.Setenv(waVersionEnvName, "")
	page := append([]byte(strings.Repeat("x", int(waVersionMaxLiveBodyBytes))), []byte(`{"client_revision":1057904940,`)...)
	waVersionHTTPClient = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(page))), Header: http.Header{}}, nil
	})}

	got := RefreshWAWebVersion(context.Background(), "boot")

	if got != stale {
		t.Fatalf("a version past the body cap must not be trusted, advertised %s", got.String())
	}
}

func TestCappedBodyTransportStopsAtTheCap(t *testing.T) {
	base := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(strings.Repeat("y", 100))), Header: http.Header{}}, nil
	})
	client := withCappedResponseBody(&http.Client{Transport: base}, 10)

	resp, err := client.Get("http://capped.invalid/")

	if err != nil {
		t.Fatalf("capped client: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read capped body: %v", err)
	}
	if len(body) != 10 {
		t.Fatalf("expected the body to stop at 10 bytes, read %d", len(body))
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

// The fallback source is a third-party document: anything but a 2.3000.<revision>
// triple with a non-zero revision must be refused, as must be a failed or oversized
// response.
func TestProductionFallbackFetchRejectsUnusablePayloads(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		status int
	}{
		{name: "foreign major", body: `{"version":[3,3000,1057620564]}`, status: http.StatusOK},
		{name: "two components", body: `{"version":[2,3000]}`, status: http.StatusOK},
		{name: "four components", body: `{"version":[2,3000,1057620564,7]}`, status: http.StatusOK},
		{name: "zero revision", body: `{"version":[2,3000,0]}`, status: http.StatusOK},
		{name: "string component", body: `{"version":[2,"3000",1057620564]}`, status: http.StatusOK},
		{name: "not json", body: `not json`, status: http.StatusOK},
		{name: "empty body", body: ``, status: http.StatusOK},
		{name: "version past the body cap", body: strings.Repeat(" ", int(waVersionMaxFallbackBodyBytes)+1) + `{"version":[2,3000,1057620564]}`, status: http.StatusOK},
		{name: "http 500", body: `{"version":[2,3000,1057620564]}`, status: http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			previousURL := waVersionFallbackURL
			waVersionFallbackURL = server.URL
			t.Cleanup(func() { waVersionFallbackURL = previousURL })

			got, err := fetchProductionFallbackWAVersion(context.Background())

			if err == nil {
				t.Fatalf("payload must be refused, parsed %s", got.String())
			}
		})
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

// whatsmeow's store variable is unsynchronized: a refresh that re-confirms the
// advertised version must not rewrite it.
func TestRefreshWAWebVersionSkipsTheWriteWhenTheVersionIsUnchanged(t *testing.T) {
	current := store.WAVersionContainer{2, 3000, 1057904940}
	withAdvertisedVersion(t, current, map[string]any{"live": liveFetch(1057904940)})
	t.Setenv(waVersionEnvName, "")
	appVersionBefore := store.BaseClientPayload.UserAgent.GetAppVersion()

	got := RefreshWAWebVersion(context.Background(), "scheduled")

	if got != current {
		t.Fatalf("expected %s to stay advertised, got %s", current.String(), got.String())
	}
	if store.BaseClientPayload.UserAgent.GetAppVersion() != appVersionBefore {
		t.Fatalf("an unchanged version must not be written to whatsmeow's store")
	}

	// Control: a newer value does rewrite it.
	fetchLiveWAVersion = liveFetch(1058000000)
	RefreshWAWebVersion(context.Background(), "scheduled")
	if store.BaseClientPayload.UserAgent.GetAppVersion() == appVersionBefore {
		t.Fatalf("a newer version must be written to whatsmeow's store")
	}
}

// The advertised version is process-wide and the 6-hour tick, the boot refresh and
// the 405 handler can overlap. Run with -race: without the mutex the concurrent
// store reads and writes are a data race.
func TestRefreshWAWebVersionConcurrentRefreshesNeverLower(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	newer := store.WAVersionContainer{2, 3000, 1057904940}
	var calls atomic.Uint32
	withAdvertisedVersion(t, stale, map[string]any{"live": func(context.Context) (store.WAVersionContainer, error) {
		// Hold the refresh open so overlapping refreshes interleave.
		time.Sleep(time.Millisecond)
		if calls.Add(1)%2 == 0 {
			return stale, nil
		}
		return newer, nil
	}})
	t.Setenv(waVersionEnvName, "")

	const workers = 16
	results := make([]store.WAVersionContainer, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = RefreshWAWebVersion(context.Background(), "scheduled")
		}(i)
	}
	wg.Wait()

	for i, got := range results {
		if got.LessThan(stale) || got[0] != stale[0] || got[1] != stale[1] {
			t.Fatalf("refresh %d lowered the advertised version: %s", i, got.String())
		}
	}
	if store.GetWAVersion() != newer {
		t.Fatalf("concurrent refreshes must end on %s, advertised %s", newer.String(), store.GetWAVersion().String())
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

// The 405 handler must be safe with no instance and no client (nil guards), and must
// not try to reconnect anything in that case.
func TestHandleClientOutdatedIsNilSafe(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": liveFetch(1057904940)})
	t.Setenv(waVersionEnvName, "")
	rec := withRecordedReconnect(t)

	handleClientOutdated(context.Background(), nil, nil)
	handleClientOutdated(context.Background(), NewDeviceInstance("ret-wa-version-test@s.whatsapp.net", nil, nil), nil)

	if store.GetWAVersion() != (store.WAVersionContainer{2, 3000, 1057904940}) {
		t.Fatalf("handler did not refresh the advertised version, got %s", store.GetWAVersion().String())
	}
	if len(rec.clients) != 0 {
		t.Fatalf("nothing to reconnect was given, reconnected %d clients", len(rec.clients))
	}
}

// After a 405 the device must not wait for the 5-minute loop: when a version it has
// not retried yet is in effect, the handler reconnects it at once. The same version
// is never retried twice, so a value WhatsApp still rejects cannot become a loop.
func TestHandleClientOutdatedReconnectsTheDeviceOncePerAdvertisedVersion(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": liveFetch(1057904940)})
	t.Setenv(waVersionEnvName, "")
	rec := withRecordedReconnect(t)
	client := &whatsmeow.Client{}
	instance := NewDeviceInstance("ret-wa-version-test@s.whatsapp.net", client, nil)

	handleClientOutdated(context.Background(), instance, client)
	if len(rec.clients) != 1 || rec.clients[0] != client {
		t.Fatalf("the device must be reconnected at once, got %d reconnects", len(rec.clients))
	}

	// WhatsApp still rejects it and no source has anything newer: no second immediate
	// retry, the 5-minute reconnect loop takes over.
	handleClientOutdated(context.Background(), instance, client)
	if len(rec.clients) != 1 {
		t.Fatalf("the same version must not be retried immediately twice, got %d reconnects", len(rec.clients))
	}

	// A newer version shows up: the device reconnects again.
	fetchLiveWAVersion = liveFetch(1058000000)
	handleClientOutdated(context.Background(), instance, client)
	if len(rec.clients) != 2 {
		t.Fatalf("a newer version must reconnect the device again, got %d reconnects", len(rec.clients))
	}
}

// When no source has anything newer, the device still gets its one immediate retry:
// a burst (WhatsApp drops every session at once) starts all handshakes on the old
// version, and the first handler refreshes it for everyone, so "nothing newer" for
// the later handlers does not mean "already tried". What must never happen is a
// second retry of the same rejected version: then the 5-minute loop takes over.
func TestHandleClientOutdatedRetriesOnceWhenNothingIsNewer(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, nil)
	t.Setenv(waVersionEnvName, "")
	rec := withRecordedReconnect(t)
	client := &whatsmeow.Client{}
	instance := NewDeviceInstance("ret-wa-version-test@s.whatsapp.net", client, nil)

	handleClientOutdated(context.Background(), instance, client)
	handleClientOutdated(context.Background(), instance, client)
	handleClientOutdated(context.Background(), instance, client)

	if store.GetWAVersion() != stale {
		t.Fatalf("expected %s to stay advertised, got %s", stale.String(), store.GetWAVersion().String())
	}
	if len(rec.clients) != 1 {
		t.Fatalf("a rejected version must be retried immediately at most once per device, got %d reconnects", len(rec.clients))
	}
}

// The advertised version is shared, so the first 405 handler refreshes it for every
// device. A later handler's own refresh then has nothing "new", but the version its
// handshake advertised was the rejected one: it must still retry.
func TestHandleClientOutdatedSecondDeviceAlsoReconnectsImmediately(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": liveFetch(1057904940)})
	t.Setenv(waVersionEnvName, "")
	rec := withRecordedReconnect(t)
	first := &whatsmeow.Client{}
	second := &whatsmeow.Client{}

	handleClientOutdated(context.Background(), NewDeviceInstance("ret-wa-version-first@s.whatsapp.net", first, nil), first)
	handleClientOutdated(context.Background(), NewDeviceInstance("ret-wa-version-second@s.whatsapp.net", second, nil), second)

	if len(rec.clients) != 2 || rec.clients[0] != first || rec.clients[1] != second {
		t.Fatalf("every device must be reconnected at once, got %d reconnects", len(rec.clients))
	}
}

// A failed reconnect must not panic the event handler or undo the refresh.
func TestHandleClientOutdatedSurvivesAFailedReconnect(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": liveFetch(1057904940)})
	t.Setenv(waVersionEnvName, "")
	rec := withRecordedReconnect(t)
	rec.err = errors.New("dial failed in test")
	client := &whatsmeow.Client{}
	instance := NewDeviceInstance("ret-wa-version-test@s.whatsapp.net", client, nil)

	handleClientOutdated(context.Background(), instance, client)

	if len(rec.clients) != 1 {
		t.Fatalf("expected exactly one reconnect attempt, got %d", len(rec.clients))
	}
	if store.GetWAVersion() != (store.WAVersionContainer{2, 3000, 1057904940}) {
		t.Fatalf("the refresh must stand, advertised %s", store.GetWAVersion().String())
	}
}

func TestClaimClientOutdatedRetryAllowsEachVersionOnce(t *testing.T) {
	instance := NewDeviceInstance("ret-wa-version-test@s.whatsapp.net", nil, nil)
	older := store.WAVersionContainer{2, 3000, 1057904940}
	newer := store.WAVersionContainer{2, 3000, 1058000000}

	if !instance.claimClientOutdatedRetry(older) {
		t.Fatalf("a version not retried yet must be allowed")
	}
	if instance.claimClientOutdatedRetry(older) {
		t.Fatalf("the same version must not be retried twice")
	}
	if instance.claimClientOutdatedRetry(store.WAVersionContainer{}) {
		t.Fatalf("a zero version must not be retried")
	}
	if !instance.claimClientOutdatedRetry(newer) {
		t.Fatalf("a newer version must be allowed")
	}

	// A new client has not retried anything yet.
	instance.SetClient(nil)
	if !instance.claimClientOutdatedRetry(newer) {
		t.Fatalf("a new client must be allowed to retry again")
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

// Wiring proof for the retry: through the event switch, the device's own client is
// the one reconnected.
func TestHandlerReconnectsTheDeviceClientOnClientOutdated(t *testing.T) {
	stale := store.WAVersionContainer{2, 3000, 1044834443}
	withAdvertisedVersion(t, stale, map[string]any{"live": liveFetch(1057904940)})
	t.Setenv(waVersionEnvName, "")
	rec := withRecordedReconnect(t)
	client := &whatsmeow.Client{}
	instance := NewDeviceInstance("ret-wa-version-test@s.whatsapp.net", client, nil)

	handler(context.Background(), instance, &events.ClientOutdated{})

	if len(rec.clients) != 1 || rec.clients[0] != client {
		t.Fatalf("the event switch must reconnect the device client, got %d reconnects", len(rec.clients))
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
