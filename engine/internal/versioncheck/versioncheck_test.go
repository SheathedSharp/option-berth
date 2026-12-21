package versioncheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCompareReleaseTags(t *testing.T) {
	for _, test := range []struct {
		a, b string
		want int
		ok   bool
	}{
		{"v1.1.2", "v1.1.2", 0, true},
		{"v1.1.2", "v1.1.3", -1, true},
		{"v1.2.0", "v1.1.9", 1, true},
		{"v2.0.0", "v1.99.99", 1, true},
		{"1.1.2", "v1.1.2", 0, true},
		{"v1.1", "v1.1.2", 0, false},
		{"dev", "v1.1.2", 0, false},
		{"v1.1.2-rc1", "v1.1.2", 0, false},
		{"v1.1.2", "nightly", 0, false},
	} {
		got, ok := Compare(test.a, test.b)
		if got != test.want || ok != test.ok {
			t.Errorf("Compare(%q, %q) = (%d, %v), want (%d, %v)", test.a, test.b, got, ok, test.want, test.ok)
		}
	}
}

func TestRelate(t *testing.T) {
	for _, test := range []struct {
		current, latest string
		want            Relation
	}{
		{"v1.1.2", "v1.1.2", Same},
		{"v1.1.2", "v1.2.0", Behind},
		{"v1.2.0", "v1.1.2", Ahead},
		{"dev", "v1.1.2", Unknown},
		{"v1.1.2", "", Unknown},
	} {
		if got := Relate(test.current, test.latest); got != test.want {
			t.Errorf("Relate(%q, %q) = %v, want %v", test.current, test.latest, got, test.want)
		}
	}
}

func TestReleasePageSource(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/releases/latest" {
			http.Redirect(w, r, "/releases/tag/v1.2.3", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	tag, err := newTestChecker(t, server.URL).fromReleasePage(context.Background())
	if err != nil {
		t.Fatalf("fromReleasePage: %v", err)
	}
	if tag != "v1.2.3" {
		t.Fatalf("tag = %q, want v1.2.3", tag)
	}
}

func TestReleasePageRejectsNonReleaseTag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/releases/tag/nightly", http.StatusFound)
	}))
	defer server.Close()

	if _, err := newTestChecker(t, server.URL).fromReleasePage(context.Background()); err == nil {
		t.Fatal("fromReleasePage accepted a non-release tag")
	}
}

func TestAPISource(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/releases/latest" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": "v1.2.3"})
	}))
	defer server.Close()

	tag, err := newTestChecker(t, server.URL).fromAPI(context.Background())
	if err != nil {
		t.Fatalf("fromAPI: %v", err)
	}
	if tag != "v1.2.3" {
		t.Fatalf("tag = %q, want v1.2.3", tag)
	}
}

func TestAPIRejectsNonReleaseTag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": "nightly"})
	}))
	defer server.Close()

	if _, err := newTestChecker(t, server.URL).fromAPI(context.Background()); err == nil {
		t.Fatal("fromAPI accepted a non-release tag")
	}
}

// The CDN index lists every tag in repository order, module tags included. It
// must pick the newest plain release itself, not the first or last entry.
func TestCDNPicksNewestRelease(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cdn" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"versions": []string{"1.9.0", "engine/v9.9.9", "1.10.0", "nightly", "v1.10.1"},
		})
	}))
	defer server.Close()

	tag, err := newTestChecker(t, server.URL).fromCDN(context.Background())
	if err != nil {
		t.Fatalf("fromCDN: %v", err)
	}
	if tag != "v1.10.1" {
		t.Fatalf("tag = %q, want v1.10.1", tag)
	}
}

func TestCDNRejectsIndexWithoutRelease(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"versions": []string{"engine/v2.0.0", "nightly"}})
	}))
	defer server.Close()

	if _, err := newTestChecker(t, server.URL).fromCDN(context.Background()); err == nil {
		t.Fatal("fromCDN accepted an index without a release tag")
	}
}

func TestLookupReusesFreshCache(t *testing.T) {
	now := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.now = func() time.Time { return now }
	calls := 0
	checker.fetch = func(context.Context) (string, error) {
		calls++
		return "v1.1.2", nil
	}

	first, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second)
	if err != nil {
		t.Fatalf("first lookup: %v", err)
	}
	second, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second)
	if err != nil {
		t.Fatalf("second lookup: %v", err)
	}
	if calls != 1 {
		t.Fatalf("fetches = %d, want the fresh cache to be reused", calls)
	}
	if first.Latest != "v1.1.2" || second.Latest != "v1.1.2" {
		t.Fatalf("states = %+v / %+v, want the cached latest", first, second)
	}
}

func TestLookupChecksAgainForAnotherBuild(t *testing.T) {
	now := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.now = func() time.Time { return now }
	calls := 0
	checker.fetch = func(context.Context) (string, error) {
		calls++
		return "v1.1.2", nil
	}

	if _, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := checker.lookup(context.Background(), "v1.2.0", false, time.Second); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("fetches = %d, want a check for the build that changed", calls)
	}
}

func TestLookupExpiresCache(t *testing.T) {
	now := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.now = func() time.Time { return now }
	calls := 0
	checker.fetch = func(context.Context) (string, error) {
		calls++
		return "v1.1.2", nil
	}

	if _, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second); err != nil {
		t.Fatal(err)
	}
	now = now.Add(SuccessTTL + time.Second)
	if _, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("fetches = %d, want the expired cache to be rechecked", calls)
	}
}

func TestLookupRemembersAFailureLongerThanASuccess(t *testing.T) {
	now := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.now = func() time.Time { return now }
	calls := 0
	checker.fetch = func(context.Context) (string, error) {
		calls++
		return "", errors.New("network down")
	}

	if _, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second); err == nil {
		t.Fatal("lookup returned nil error for a failed check")
	}
	// A successful answer would be stale by now; the failure is not.
	now = now.Add(SuccessTTL + time.Second)
	if _, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second); err != nil {
		t.Fatalf("cached failure: %v", err)
	}
	if calls != 1 {
		t.Fatalf("fetches = %d, want the failure to be reused", calls)
	}
	// Past the failure TTL the feed is tried again.
	now = now.Add(FailureTTL)
	if _, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second); err == nil {
		t.Fatal("lookup did not retry after the failure TTL")
	}
	if calls != 2 {
		t.Fatalf("fetches = %d, want a retry after the failure TTL", calls)
	}
}

// A budget this program set is not evidence about the feed. The next welcome
// screen has to be allowed to try again long before an unreachable feed would
// be retried, otherwise one slow answer hides a release for half an hour.
func TestLookupRetriesATimeoutLongBeforeAnUnreachableFeed(t *testing.T) {
	now := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.now = func() time.Time { return now }
	calls := 0
	checker.fetch = func(ctx context.Context) (string, error) {
		calls++
		<-ctx.Done()
		return "", ctx.Err()
	}

	state, err := checker.lookup(context.Background(), "v1.1.2", false, 10*time.Millisecond)
	if err == nil {
		t.Fatal("lookup returned nil error for a check its own budget cut off")
	}
	if state.Failure != FailureTimeout {
		t.Fatalf("failure = %q, want %q", state.Failure, FailureTimeout)
	}
	if state.Latest != "" || state.Error == "" {
		t.Fatalf("state = %+v, want no latest and a recorded failure", state)
	}

	// Recorded, so the next welcome does not pay for the same slow answer twice.
	cached, err := checker.lookup(context.Background(), "v1.1.2", false, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("cached timeout: %v", err)
	}
	if calls != 1 {
		t.Fatalf("fetches = %d, want the recorded timeout to be reused", calls)
	}
	if cached.Failure != FailureTimeout {
		t.Fatalf("cached failure = %q, want it kept", cached.Failure)
	}

	now = now.Add(TimeoutTTL + time.Second)
	if _, err := checker.lookup(context.Background(), "v1.1.2", false, 10*time.Millisecond); err == nil {
		t.Fatal("lookup did not retry after the timeout TTL")
	}
	if calls != 2 {
		t.Fatalf("fetches = %d, want a retry after the timeout TTL", calls)
	}
}

// A feed that cannot be reached at all keeps the long window: retrying it every
// couple of minutes would only add its timeout to more runs.
func TestLookupKeepsAnUnreachableFeedForTheLongWindow(t *testing.T) {
	now := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.now = func() time.Time { return now }
	calls := 0
	checker.fetch = func(context.Context) (string, error) {
		calls++
		return "", errors.New("dial tcp: connection refused")
	}

	state, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second)
	if err == nil {
		t.Fatal("lookup returned nil error for an unreachable feed")
	}
	if state.Failure != FailureUnreachable {
		t.Fatalf("failure = %q, want %q", state.Failure, FailureUnreachable)
	}
	now = now.Add(TimeoutTTL + time.Second)
	if _, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second); err != nil {
		t.Fatalf("cached unreachable feed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("fetches = %d, want the unreachable feed to stay cached past the timeout TTL", calls)
	}
}

// Every source answering, but with something that is not a release, is a
// different failure again: the feed is reachable and the answer is unusable.
func TestLookupClassifiesAnUnusableAnswer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()

	state, err := newTestChecker(t, server.URL).lookup(context.Background(), "v1.1.2", false, time.Second)
	if err == nil {
		t.Fatal("lookup returned nil error for sources that answered with 500")
	}
	if state.Failure != FailureProtocol {
		t.Fatalf("failure = %q, want %q", state.Failure, FailureProtocol)
	}
	if !strings.Contains(state.Error, "500") {
		t.Fatalf("error = %q, want the answer that could not be used", state.Error)
	}
}

func TestReadCachedAndMarkOSNotified(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	c := newTestChecker(t, "http://127.0.0.1:1")
	c.now = func() time.Time { return now }
	c.successTTL = 6 * time.Hour
	c.fetch = func(context.Context) (string, error) { return "v4.1.0", nil }

	state, err := c.lookup(context.Background(), "v4.0.1", false, time.Second)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if state.Latest != "v4.1.0" || state.OSNotified != "" {
		t.Fatalf("initial state = %+v", state)
	}

	c.markOSNotified("v4.0.1", "v4.1.0")
	cached, ok := c.readFresh("v4.0.1")
	if !ok || cached.OSNotified != "v4.1.0" {
		t.Fatalf("readFresh after markOSNotified = (%+v, %v)", cached, ok)
	}

	// Refreshing after TTL preserves OSNotified so the same release does not
	// fire a second OS notification.
	now = now.Add(7 * time.Hour)
	refreshed, err := c.lookup(context.Background(), "v4.0.1", false, time.Second)
	if err != nil {
		t.Fatalf("refreshed lookup: %v", err)
	}
	if refreshed.OSNotified != "v4.1.0" {
		t.Fatalf("OSNotified lost across refresh: %+v", refreshed)
	}
}

// The production path, not the fetch seam: every source is still silent when
// the budget ends, which is the failure #348 saw on a slow link.
func TestLookupTimesOutOnSlowSources(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()

	state, err := newTestChecker(t, server.URL).lookup(context.Background(), "v1.1.2", false, 20*time.Millisecond)
	if err == nil {
		t.Fatal("lookup returned nil error for sources that never answered")
	}
	if state.Failure != FailureTimeout {
		t.Fatalf("failure = %q, want %q", state.Failure, FailureTimeout)
	}
}

// One source losing the race must not outlive the answer: cancelling the rest is
// what keeps a fast source from leaving three requests running behind it, and
// the classification must not turn that cancellation into a feed failure.
func TestLookupCancelsTheSourcesThatLoseTheRace(t *testing.T) {
	finished := make(chan struct{})
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.fetch = func(ctx context.Context) (string, error) {
		return firstRelease(ctx,
			func(ctx context.Context) (string, error) {
				<-ctx.Done()
				close(finished)
				return "", ctx.Err()
			},
			func(context.Context) (string, error) { return "v1.2.0", nil },
		)
	}

	state, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if state.Latest != "v1.2.0" || state.Failure != FailureNone {
		t.Fatalf("state = %+v, want the winning release and no failure", state)
	}
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the source that lost the race was never cancelled")
	}
}

func TestLookupForceSkipsCache(t *testing.T) {
	now := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.now = func() time.Time { return now }
	calls := 0
	checker.fetch = func(context.Context) (string, error) {
		calls++
		return "v1.1.2", nil
	}

	if _, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := checker.lookup(context.Background(), "v1.1.2", true, time.Second); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("fetches = %d, want --check to bypass the cache", calls)
	}
}

func TestLookupRecordsFailureAsUnknown(t *testing.T) {
	now := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.now = func() time.Time { return now }
	calls := 0
	checker.fetch = func(context.Context) (string, error) {
		calls++
		return "", errors.New("network down")
	}

	state, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second)
	if err == nil {
		t.Fatal("lookup returned nil error for a failed check")
	}
	if state.Latest != "" || state.Error == "" {
		t.Fatalf("state = %+v, want no latest and a recorded failure", state)
	}

	// A failed attempt is still an attempt: the next welcome must not retry
	// immediately, and it must not turn the failure into "latest".
	cached, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second)
	if err != nil {
		t.Fatalf("cached lookup: %v", err)
	}
	if calls != 1 {
		t.Fatalf("fetches = %d, want the failure to be cached", calls)
	}
	if cached.Latest != "" || cached.Error == "" {
		t.Fatalf("cached state = %+v, want the recorded failure", cached)
	}
}

// A release announced once stays announced: refreshing the cache must not
// bring the footer back on the next command, and a newer release must get its
// own announcement.
func TestMarkNotifiedSurvivesLaterChecks(t *testing.T) {
	now := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.now = func() time.Time { return now }
	calls := 0
	checker.fetch = func(context.Context) (string, error) {
		calls++
		return "v1.2.0", nil
	}

	if _, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second); err != nil {
		t.Fatal(err)
	}
	checker.markNotified("v1.1.2", "v1.2.0")

	// Still fresh: the cached answer carries the marker.
	cached, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second)
	if err != nil || cached.Notified != "v1.2.0" {
		t.Fatalf("cached state = %+v, %v, want the announced release", cached, err)
	}
	// Past the TTL a new check runs, but the marker is carried forward.
	now = now.Add(SuccessTTL + time.Second)
	refreshed, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("fetches = %d, want the expired cache to be rechecked", calls)
	}
	if refreshed.Notified != "v1.2.0" || refreshed.Latest != "v1.2.0" {
		t.Fatalf("refreshed state = %+v, want the marker and the latest", refreshed)
	}
}

func TestMarkNotifiedIgnoresAnotherBuild(t *testing.T) {
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.fetch = func(context.Context) (string, error) { return "v1.2.0", nil }
	if _, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second); err != nil {
		t.Fatal(err)
	}
	checker.markNotified("v1.0.0", "v1.2.0")
	cached, ok := checker.read()
	if !ok || cached.Notified != "" {
		t.Fatalf("state = %+v, %v, want no marker for another build", cached, ok)
	}
}

func TestLookupWritesOwnerOnlyState(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("mode bits are POSIX-only")
	}
	checker := newTestChecker(t, "http://127.0.0.1:1")
	checker.fetch = func(context.Context) (string, error) { return "v1.1.2", nil }
	if _, err := checker.lookup(context.Background(), "v1.1.2", false, time.Second); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(checker.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("state mode = %o, want 600", got)
	}
}

func TestFirstReleaseReturnsFirstSuccess(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	tag, err := firstRelease(context.Background(),
		func(context.Context) (string, error) {
			<-release
			return "", errors.New("blocked")
		},
		func(context.Context) (string, error) { return "v1.0.0", nil },
	)
	if err != nil {
		t.Fatalf("firstRelease: %v", err)
	}
	if tag != "v1.0.0" {
		t.Fatalf("tag = %q, want v1.0.0", tag)
	}
}

func TestFirstReleaseReportsEveryFailure(t *testing.T) {
	_, err := firstRelease(context.Background(),
		func(context.Context) (string, error) { return "", errors.New("page down") },
		func(context.Context) (string, error) { return "", errors.New("api down") },
	)
	if err == nil {
		t.Fatal("firstRelease returned nil error")
	}
	for _, want := range []string{"page down", "api down"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}
}

func TestFirstReleasePreservesTimeoutCause(t *testing.T) {
	cause := fmt.Errorf("dial: %w", context.DeadlineExceeded)
	_, err := firstRelease(context.Background(),
		func(context.Context) (string, error) { return "", cause },
		func(context.Context) (string, error) { return "", errors.New("api down") },
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want the timeout cause preserved", err)
	}
}

func TestEnabledFrom(t *testing.T) {
	for _, test := range []struct {
		name     string
		env      string
		terminal bool
		want     bool
	}{
		{"terminal", "", true, true},
		{"no terminal", "", false, false},
		{"opted out", "1", true, false},
		{"explicit zero keeps it on", "0", true, true},
		{"explicit false keeps it on", "false", true, true},
		{"arbitrary value opts out", "quiet", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := enabledFrom(func(string) string { return test.env }, test.terminal)
			if got != test.want {
				t.Fatalf("enabledFrom(%q, %v) = %v, want %v", test.env, test.terminal, got, test.want)
			}
		})
	}
}

// The three budgets answer three different questions: how long the first screen
// may wait for a real answer, how long a command that has already done its work
// may wait for the same answer, and how long the caller who explicitly asked
// may wait. docs/cli.md states all three, so they are pinned here.
func TestBudgetsAreOrderedForTheirCallSites(t *testing.T) {
	if WelcomeTimeout <= FooterGrace {
		t.Fatalf("welcome budget %s, footer grace %s: a command that already ran must not wait as long as the first screen",
			WelcomeTimeout, FooterGrace)
	}
	if CheckTimeout <= WelcomeTimeout {
		t.Fatalf("explicit check %s, welcome budget %s: the caller who asked for the answer gets the longest wait",
			CheckTimeout, WelcomeTimeout)
	}
	if WelcomeTimeout != 2*time.Second || FooterGrace != 250*time.Millisecond || CheckTimeout != 6*time.Second {
		t.Fatalf("budgets = %s / %s / %s, want the 2s / 250ms / 6s docs/cli.md states",
			WelcomeTimeout, FooterGrace, CheckTimeout)
	}
}

func newTestChecker(t *testing.T, baseURL string) *checker {
	t.Helper()
	return &checker{
		client:     newClient(),
		releaseURL: baseURL + "/releases/latest",
		apiURL:     baseURL + "/api/releases/latest",
		cdnURL:     baseURL + "/cdn",
		statePath:  filepath.Join(t.TempDir(), "update-check.json"),
		now:        time.Now,
		successTTL: SuccessTTL,
		failureTTL: FailureTTL,
		timeoutTTL: TimeoutTTL,
	}
}
