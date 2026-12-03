package account

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/nicko170/aiproxy/internal/config"
	"github.com/nicko170/aiproxy/internal/provider"
	"github.com/nicko170/aiproxy/internal/provider/anthropic"
)

func oauthCred() provider.Credential {
	return provider.Credential{
		Type: provider.CredentialOAuth, AccessToken: "at", RefreshToken: "rt",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}
}

func mgr(t *testing.T, accts ...config.Account) *Manager {
	t.Helper()
	return New(accts, map[string]provider.Provider{"stub": &stubProvider{}}, Options{
		SwitchThreshold: 0.98,
		SessionAffinity: true,
	})
}

func acct(id string, priority int) config.Account {
	return config.Account{ID: id, Provider: "stub", Label: id, Priority: priority, Credential: oauthCred()}
}

func TestSelectPrefersLowestPriority(t *testing.T) {
	m := mgr(t, acct("high", 10), acct("low", 0))

	got, err := m.Select(SelectRequest{Model: "claude-sonnet"})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "low" {
		t.Errorf("selected %q, want low", got.ID)
	}
}

func TestSelectSkipsDisabledErroredAndExcluded(t *testing.T) {
	m := mgr(t, acct("a", 0), acct("b", 1), acct("c", 2))
	// Whitebox: mutate the live account directly. Get/All/Select hand out
	// value copies now, so there is no pointer-returning accessor to mutate
	// through from outside the package.
	m.byID["a"].Disabled = true
	m.byID["b"].Status = StatusErrored

	got, err := m.Select(SelectRequest{})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "c" {
		t.Errorf("selected %q, want c", got.ID)
	}

	if _, err := m.Select(SelectRequest{Exclude: map[string]bool{"c": true}}); !errors.Is(err, ErrNoAccount) {
		t.Errorf("err = %v, want ErrNoAccount once every candidate is out", err)
	}
}

func TestSelectSkipsRateLimitedUntilItLapses(t *testing.T) {
	m := mgr(t, acct("a", 0), acct("b", 1))
	m.MarkRateLimited("a", time.Hour)

	got, _ := m.Select(SelectRequest{})
	if got.ID != "b" {
		t.Fatalf("selected %q, want b while a is rate limited", got.ID)
	}

	m.ClearRateLimited("a")
	got, _ = m.Select(SelectRequest{})
	if got.ID != "a" {
		t.Errorf("selected %q, want a once the hold clears", got.ID)
	}
}

func TestSelectSkipsAccountOverSwitchThreshold(t *testing.T) {
	m := mgr(t, acct("a", 0), acct("b", 1))
	m.UpdateQuota("a", []provider.QuotaBucket{{Name: "5h", Utilization: 0.99}})

	got, _ := m.Select(SelectRequest{Model: "claude-sonnet"})
	if got.ID != "b" {
		t.Errorf("selected %q, want b — a is over the switch threshold", got.ID)
	}
}

// The consequence of the header-scale bug, end to end through the real parse
// path rather than a hand-set struct field: an account whose header reports
// utilization above the switch threshold must be skipped by Select for that
// model. 0.99 is a realistic in-range fraction for the
// anthropic-ratelimit-unified-*-utilization header (see
// internal/provider/anthropic/scale.go) — if parseBuckets ever again divides
// this by 100, it reads back as 0.0099, stays under the 0.98 threshold, and
// this test fails by selecting "a" instead of "b".
func TestSelectSkipsAccountAtRealHeaderUtilizationAboveThreshold(t *testing.T) {
	m := mgr(t, acct("a", 0), acct("b", 1))

	h := http.Header{}
	h.Set("anthropic-ratelimit-unified-5h-status", "allowed")
	h.Set("anthropic-ratelimit-unified-5h-utilization", "0.99")
	out := anthropic.Classify(&http.Response{StatusCode: http.StatusOK, Header: h})
	m.UpdateQuota("a", out.Buckets)

	got, err := m.Select(SelectRequest{Model: "claude-sonnet-5"})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "b" {
		t.Errorf("selected %q, want b — a's real header utilization (0.99) is over the switch threshold", got.ID)
	}
}

// A spent per-model bucket must exclude the account for THAT model only. An
// account out of one model's weekly quota still serves every other model.
func TestSelectModelScopedBucketOnlyBlocksThatModel(t *testing.T) {
	m := mgr(t, acct("a", 0), acct("b", 1))
	m.UpdateQuota("a", []provider.QuotaBucket{
		{Name: "7d_fable", Utilization: 1, Status: "rejected"},
	})

	got, _ := m.Select(SelectRequest{Model: "claude-fable-5"})
	if got.ID != "b" {
		t.Errorf("fable request selected %q, want b", got.ID)
	}

	got, _ = m.Select(SelectRequest{Model: "claude-sonnet-5"})
	if got.ID != "a" {
		t.Errorf("sonnet request selected %q, want a — only fable is spent", got.ID)
	}
}

func TestSelectBreaksPriorityTiesBySoonestReset(t *testing.T) {
	m := mgr(t, acct("later", 0), acct("sooner", 0))
	now := time.Now()
	m.UpdateQuota("later", []provider.QuotaBucket{
		{Name: "7d", Utilization: 0.5, ResetsAt: now.Add(48 * time.Hour).UnixMilli()},
	})
	m.UpdateQuota("sooner", []provider.QuotaBucket{
		{Name: "7d", Utilization: 0.5, ResetsAt: now.Add(2 * time.Hour).UnixMilli()},
	})

	got, _ := m.Select(SelectRequest{})
	if got.ID != "sooner" {
		t.Errorf("selected %q, want sooner — spend the quota that expires first", got.ID)
	}
}

// An unknown reset (0) must sort last: a bucket with a known reset is spent
// before one whose reset we cannot observe, even at equal priority. The
// existing tie-break test never exercises this because both its accounts have
// known resets.
func TestSelectPrefersKnownResetOverUnknown(t *testing.T) {
	m := mgr(t, acct("known", 0), acct("unknown", 0))
	m.UpdateQuota("known", []provider.QuotaBucket{
		{Name: "7d", Utilization: 0.5, ResetsAt: time.Now().Add(2 * time.Hour).UnixMilli()},
	})
	// "unknown" carries no bucket at all, so soonestReset reports 0.

	got, err := m.Select(SelectRequest{})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "known" {
		t.Errorf("selected %q, want known — an unknown reset must sort last", got.ID)
	}
}

// The case the old min-across-buckets key could not see. Every account carries
// both a 5h and a 7d window, and the 5h almost always resets sooner, so taking
// the minimum made the sort key effectively "whose 5h resets first" and an
// expiring WEEKLY window invisible.
//
// Here "weekly" is about to lose nearly a full weekly allowance in three hours;
// "fivehour" loses half a 5h allowance in thirty minutes and regenerates it
// five hours later. The weekly loss is the larger one and must win.
func TestSelectPrefersAnExpiringWeeklyOverAnImminentFiveHour(t *testing.T) {
	m := mgr(t, acct("fivehour", 0), acct("weekly", 0))
	now := time.Now()
	m.UpdateQuota("fivehour", []provider.QuotaBucket{
		{Name: "5h", Utilization: 0.5, ResetsAt: now.Add(30 * time.Minute).UnixMilli()},
		{Name: "7d", Utilization: 0.5, ResetsAt: now.Add(6 * 24 * time.Hour).UnixMilli()},
	})
	m.UpdateQuota("weekly", []provider.QuotaBucket{
		{Name: "5h", Utilization: 0.5, ResetsAt: now.Add(45 * time.Minute).UnixMilli()},
		{Name: "7d", Utilization: 0.1, ResetsAt: now.Add(3 * time.Hour).UnixMilli()},
	})

	got, _ := m.Select(SelectRequest{})
	if got.ID != "weekly" {
		t.Errorf("selected %q, want weekly — a nearly-unused weekly window expiring in 3h "+
			"is a bigger loss than half a 5h window expiring in 30m", got.ID)
	}
}

// An imminent reset on a window with nothing left in it is not an opportunity.
// Ranking on reset time alone would send traffic to an account that can only
// answer with a 429 and a rotation.
func TestSelectIgnoresAnExpiringWindowWithNoHeadroomLeft(t *testing.T) {
	m := mgr(t, acct("spent", 0), acct("roomy", 0))
	now := time.Now()
	m.UpdateQuota("spent", []provider.QuotaBucket{
		{Name: "5h", Utilization: 0.97, ResetsAt: now.Add(30 * time.Minute).UnixMilli()},
	})
	m.UpdateQuota("roomy", []provider.QuotaBucket{
		{Name: "5h", Utilization: 0.2, ResetsAt: now.Add(4 * time.Hour).UnixMilli()},
	})

	got, _ := m.Select(SelectRequest{})
	if got.ID != "roomy" {
		t.Errorf("selected %q, want roomy — 3%% of a window expiring in 30m is not worth chasing", got.ID)
	}
}

// A reset timestamp already in the past is stale data, not an infinitely urgent
// window. Dividing by a non-positive remaining time would score it above every
// real candidate and pin selection to whichever account had the oldest reading.
func TestSelectIgnoresAResetAlreadyInThePast(t *testing.T) {
	m := mgr(t, acct("stale", 0), acct("live", 0))
	now := time.Now()
	m.UpdateQuota("stale", []provider.QuotaBucket{
		{Name: "5h", Utilization: 0.1, ResetsAt: now.Add(-10 * time.Minute).UnixMilli()},
	})
	m.UpdateQuota("live", []provider.QuotaBucket{
		{Name: "5h", Utilization: 0.5, ResetsAt: now.Add(30 * time.Minute).UnixMilli()},
	})

	got, _ := m.Select(SelectRequest{})
	if got.ID != "live" {
		t.Errorf("selected %q, want live — a reset in the past must not outrank a real window", got.ID)
	}
}

// A model-scoped window must only weigh on requests for that model. Without
// this, an exhausted Opus weekly window would drag Sonnet traffic off an
// account that has plenty of Sonnet allowance left.
func TestSelectScoresModelScopedWindowsOnlyForThatModel(t *testing.T) {
	m := mgr(t, acct("opusheavy", 0), acct("plain", 0))
	now := time.Now()
	m.UpdateQuota("opusheavy", []provider.QuotaBucket{
		{Name: "5h", Utilization: 0.9, ResetsAt: now.Add(4 * time.Hour).UnixMilli()},
		{Name: "7d_opus", Utilization: 0.05, ResetsAt: now.Add(2 * time.Hour).UnixMilli()},
	})
	m.UpdateQuota("plain", []provider.QuotaBucket{
		{Name: "5h", Utilization: 0.5, ResetsAt: now.Add(4 * time.Hour).UnixMilli()},
	})

	// For Opus the nearly-untouched weekly Opus window expiring in 2h dominates.
	if got, _ := m.Select(SelectRequest{Model: "claude-opus-5"}); got.ID != "opusheavy" {
		t.Errorf("opus selected %q, want opusheavy — its opus weekly window is about to expire unused", got.ID)
	}
	// For Sonnet that window does not apply, leaving only the 5h comparison.
	if got, _ := m.Select(SelectRequest{Model: "claude-sonnet-5"}); got.ID != "plain" {
		t.Errorf("sonnet selected %q, want plain — an opus-scoped window must not steer sonnet", got.ID)
	}
}

func TestWindowHours(t *testing.T) {
	cases := []struct {
		name string
		want float64
	}{
		{"5h", 5},
		{"7d", 168},
		{"7d_oi", 168},
		{"7d_opus", 168},
		{"1w", 168},
		{"", 1},
		{"h", 1},
		{"xd", 1},
		{"0h", 1},
		{"5y", 1}, // unrecognised unit weighs 1 rather than guessing
	}
	for _, c := range cases {
		if got := windowHours(c.name); got != c.want {
			t.Errorf("windowHours(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

// A paused account stays selectable (a hinted throttle should queue requests
// on the same warm account rather than push the burst elsewhere) but must not
// be preferred over a healthy one.
func TestSelectDeprioritizesPausedAccountWithoutExcludingIt(t *testing.T) {
	m := mgr(t, acct("better", 0), acct("worse", 5))
	m.PauseAccount("better", time.Hour)

	got, err := m.Select(SelectRequest{})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "worse" {
		t.Errorf("selected %q, want worse — a paused account must not outrank a healthy one", got.ID)
	}

	// With nothing healthier available, the paused account is still returned
	// rather than refused outright.
	m.PauseAccount("worse", time.Hour)
	got, err = m.Select(SelectRequest{})
	if err != nil {
		t.Fatalf("Select with both paused: %v", err)
	}
	if got.ID != "better" {
		t.Errorf("selected %q, want better — priority still breaks the tie among paused accounts", got.ID)
	}
}

func TestSelectHonoursSessionAffinityThenYields(t *testing.T) {
	m := mgr(t, acct("a", 0), acct("b", 0))
	m.RecordSession("sess-1", "b")

	got, _ := m.Select(SelectRequest{SessionID: "sess-1"})
	if got.ID != "b" {
		t.Errorf("selected %q, want the affined account b over an equal-priority peer", got.ID)
	}

	// When the affined account becomes ineligible, affinity yields.
	m.MarkRateLimited("b", time.Hour)
	got, _ = m.Select(SelectRequest{SessionID: "sess-1"})
	if got.ID != "a" {
		t.Errorf("selected %q, want a once b is ineligible", got.ID)
	}
}

// A session that spilled onto a fallback tier while the primary tier was spent
// must come home once the primary recovers. Holding it on the fallback for the
// sake of a warm cache drains an allowance the operator ranked as last resort —
// and a fallback with only a weekly window never goes ineligible on its own, so
// the session would otherwise stay there for days. One cold cache write is the
// price, and it is paid at most once per primary window reset.
func TestSelectAffinityYieldsToABetterPriorityOnceItRecovers(t *testing.T) {
	m := mgr(t, acct("primary", 0), acct("fallback", 1))
	m.UpdateQuota("primary", []provider.QuotaBucket{{Name: "5h", Utilization: 1}})

	if got := mustSelect(t, m, SelectRequest{SessionID: "s"}); got != "fallback" {
		t.Fatalf("selected %q, want fallback while primary is spent", got)
	}
	m.RecordSession("s", "fallback")

	// Still spent: the session keeps its warm fallback.
	if got := mustSelect(t, m, SelectRequest{SessionID: "s"}); got != "fallback" {
		t.Errorf("selected %q, want fallback to hold while primary is still spent", got)
	}

	// The primary's window resets.
	m.UpdateQuota("primary", []provider.QuotaBucket{{Name: "5h", Utilization: 0}})
	if got := mustSelect(t, m, SelectRequest{SessionID: "s"}); got != "primary" {
		t.Errorf("selected %q, want primary: affinity must not hold a session on a worse priority", got)
	}
}

// A bucket with no identifiable model token must fail closed: it binds every
// model rather than being silently ignored for all of them. modelBucketName
// (internal/provider/anthropic) guarantees such a bucket is never named with
// an unresolved "_<token>" suffix; this exercises the consequence end to end.
func TestSelectUnscopedRejectedBucketBlocksEveryModel(t *testing.T) {
	m := mgr(t, acct("a", 0), acct("b", 1))
	m.UpdateQuota("a", []provider.QuotaBucket{
		{Name: "7d", Utilization: 1, Status: "rejected"},
	})

	for _, model := range []string{"claude-sonnet-5", "claude-fable-5", ""} {
		got, err := m.Select(SelectRequest{Model: model})
		if err != nil {
			t.Fatalf("Select(%q): %v", model, err)
		}
		if got.ID != "b" {
			t.Errorf("Select(%q) = %q, want b — an unscoped rejected bucket must block every model", model, got.ID)
		}
	}
}

// Select must never hand out a live *Account: a caller reading the result
// would then race EnsureFresh writing a.Credential under the lock, and
// Credential is three plain strings — a torn read produces a garbage token,
// not merely a stale one. This is the gate for that: Select runs in a loop
// concurrently with a forced EnsureFresh on the same account, reading the
// returned Account's Credential every time. It must pass under -race, and it
// must do so because Select/Get/All return value copies, not because nothing
// happened to race.
func TestSelectDoesNotRaceWithEnsureFresh(t *testing.T) {
	m := mgr(t, acct("a", 0))

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = m.EnsureFresh(context.Background(), "a", true)
		}
	}()

	for i := 0; i < 500; i++ {
		got, err := m.Select(SelectRequest{})
		if err != nil {
			continue // may be transiently ineligible; not what this test checks
		}
		// Read every field a consumer would read; under -race a torn write
		// would be caught here if this were still a live pointer.
		_ = got.Credential.AccessToken
		_ = got.Credential.RefreshToken
		_ = got.Credential.ExpiresAt
	}
	close(stop)
	wg.Wait()
}

// Routing follows discovered access: an account that cannot reach a model is
// not a candidate for it, whatever its priority or quota says.
func TestSelectSkipsAnAccountWithoutTheModel(t *testing.T) {
	m := mgr(t, acct("haiku-only", 0), acct("everything", 5))
	m.UpdateModels("haiku-only", []provider.Model{{ID: "claude-haiku-4-5"}})
	m.UpdateModels("everything", []provider.Model{{ID: "claude-haiku-4-5"}, {ID: "claude-opus-5"}})

	got, err := m.Select(SelectRequest{Model: "claude-opus-5"})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "everything" {
		t.Errorf("selected %q; only that account can reach claude-opus-5", got.ID)
	}
}

// An account whose catalogue has never been read must stay usable. Failing
// closed would take a freshly added account out of service until its first
// probe, which is the startup blindness the prober fix removed.
func TestSelectTreatsAnUnknownCatalogueAsEligible(t *testing.T) {
	m := mgr(t, acct("unprobed", 0))
	got, err := m.Select(SelectRequest{Model: "anything-at-all"})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "unprobed" {
		t.Errorf("selected %q", got.ID)
	}
}

func TestSelectReportsNoAccountWhenNobodyHasTheModel(t *testing.T) {
	m := mgr(t, acct("a", 0))
	m.UpdateModels("a", []provider.Model{{ID: "claude-haiku-4-5"}})
	if _, err := m.Select(SelectRequest{Model: "gpt-5.6-sol"}); !errors.Is(err, ErrNoAccount) {
		t.Errorf("err = %v, want ErrNoAccount", err)
	}
}

// A discovery failure must not empty a catalogue: that would silently take
// every model on the account out of service for a reason unrelated to health.
func TestUpdateModelsIgnoresAnEmptyList(t *testing.T) {
	m := mgr(t, acct("a", 0))
	m.UpdateModels("a", []provider.Model{{ID: "claude-opus-5"}})
	m.UpdateModels("a", nil)
	if _, err := m.Select(SelectRequest{Model: "claude-opus-5"}); err != nil {
		t.Errorf("Select after a failed refresh: %v; the previous catalogue must survive", err)
	}
	// The discriminating half: claude-opus-5 alone cannot tell "catalogue
	// survived" from "catalogue was wiped to nil", because a nil catalogue is
	// eligible for every model too. A model that was never in the original
	// catalogue only succeeds if the empty update actually replaced it with
	// nil; if the guard held, "a" still serves only claude-opus-5 and this
	// must fail with ErrNoAccount.
	if _, err := m.Select(SelectRequest{Model: "claude-haiku-4-5"}); !errors.Is(err, ErrNoAccount) {
		t.Errorf("err = %v, want ErrNoAccount; the empty update must not have wiped the catalogue to nil", err)
	}
}

func TestBucketAppliesTo(t *testing.T) {
	cases := []struct {
		bucket, model string
		want          bool
	}{
		{"5h", "claude-sonnet-5", true},
		{"7d", "claude-sonnet-5", true},
		{"7d_fable", "claude-fable-5", true},
		{"7d_fable", "claude-sonnet-5", false},
		{"7d_sonnet", "claude-sonnet-5", true},
		{"7d_fable", "", true}, // unknown model: assume every bucket binds
	}
	for _, c := range cases {
		if got := BucketAppliesTo(c.bucket, c.model); got != c.want {
			t.Errorf("BucketAppliesTo(%q, %q) = %v, want %v", c.bucket, c.model, got, c.want)
		}
	}
}

// A pin is a live override: it outranks session affinity and the whole
// expiring-allowance ranking, because the operator has just said "use this one".
func TestSelectPrefersThePinnedAccountOverRankingAndAffinity(t *testing.T) {
	m := mgr(t, acct("ranked", 0), acct("pinned", 9))
	now := time.Now()
	// "ranked" would win on every existing rule: better priority, and an
	// allowance about to expire.
	m.UpdateQuota("ranked", []provider.QuotaBucket{
		{Name: "5h", Utilization: 0.1, ResetsAt: now.Add(10 * time.Minute).UnixMilli()},
	})
	m.RecordSession("sess", "ranked")

	if err := m.Pin("pinned"); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	got, err := m.Select(SelectRequest{Model: "claude-sonnet-5", SessionID: "sess"})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "pinned" {
		t.Errorf("selected %q, want the pinned account to win outright", got.ID)
	}
}

// The retry loop puts an account it has already failed on into Exclude. A pin
// that ignored that could never rotate — the request would spin against the
// same failing account until the budget ran out.
func TestSelectYieldsAPinnedAccountThatIsAlreadyExcluded(t *testing.T) {
	m := mgr(t, acct("pinned", 0), acct("other", 1))
	if err := m.Pin("pinned"); err != nil {
		t.Fatal(err)
	}
	got, err := m.Select(SelectRequest{Exclude: map[string]bool{"pinned": true}})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "other" {
		t.Errorf("selected %q, want rotation away from an excluded pin", got.ID)
	}
	// Already-tried is not exhausted. The pin must survive for the next request.
	if m.Pinned() != "pinned" {
		t.Errorf("Pinned() = %q; being excluded for one request must not clear it", m.Pinned())
	}
}

// The pin is one-shot: spent means done, and it does not come back when the
// window resets.
func TestPinClearsWhenTheAccountRunsOutOfQuota(t *testing.T) {
	m := mgr(t, acct("pinned", 0), acct("other", 1))
	if err := m.Pin("pinned"); err != nil {
		t.Fatal(err)
	}
	m.UpdateQuota("pinned", []provider.QuotaBucket{
		{Name: "5h", Utilization: 0.99, ResetsAt: time.Now().Add(time.Hour).UnixMilli()},
	})

	got, err := m.Select(SelectRequest{})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "other" {
		t.Errorf("selected %q, want a fall back once the pin is spent", got.ID)
	}
	if m.Pinned() != "" {
		t.Errorf("Pinned() = %q, want the one-shot pin cleared", m.Pinned())
	}
}

// A model this account cannot serve is not exhaustion. Clearing here would kill
// the pin the first time an unrelated request named a model it lacks.
func TestPinSurvivesAModelItCannotServe(t *testing.T) {
	m := mgr(t, acct("pinned", 0), acct("other", 1))
	m.UpdateModels("pinned", []provider.Model{{ID: "claude-opus-5"}})
	m.UpdateModels("other", []provider.Model{{ID: "claude-haiku-4-5"}})
	if err := m.Pin("pinned"); err != nil {
		t.Fatal(err)
	}

	got, err := m.Select(SelectRequest{Model: "claude-haiku-4-5"})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "other" {
		t.Errorf("selected %q, want the account that serves the model", got.ID)
	}
	if m.Pinned() != "pinned" {
		t.Errorf("Pinned() = %q; a model mismatch is not exhaustion", m.Pinned())
	}
}

// A transient hold is not exhaustion either — it clears on its own.
func TestPinSurvivesATransientRateLimitHold(t *testing.T) {
	m := mgr(t, acct("pinned", 0), acct("other", 1))
	if err := m.Pin("pinned"); err != nil {
		t.Fatal(err)
	}
	m.MarkRateLimited("pinned", time.Minute)

	if _, err := m.Select(SelectRequest{}); err != nil {
		t.Fatalf("Select: %v", err)
	}
	if m.Pinned() != "pinned" {
		t.Errorf("Pinned() = %q; a rate-limit hold expires on its own", m.Pinned())
	}
}

// A model-scoped exhaustion leaves the account useful for everything else, so
// it must not end an override the operator set for general traffic.
func TestPinSurvivesAModelScopedExhaustion(t *testing.T) {
	m := mgr(t, acct("pinned", 0), acct("other", 1))
	if err := m.Pin("pinned"); err != nil {
		t.Fatal(err)
	}
	m.UpdateQuota("pinned", []provider.QuotaBucket{
		{Name: "7d_opus", Utilization: 1, Status: "rejected", ResetsAt: time.Now().Add(time.Hour).UnixMilli()},
		{Name: "5h", Utilization: 0.2, ResetsAt: time.Now().Add(time.Hour).UnixMilli()},
	})

	// Ask for the very model whose scoped window is spent. That makes the
	// account ineligible for THIS request, which is the only way to reach the
	// exhaustion check at all — asking for an unrelated model leaves the
	// account eligible and the check never runs.
	got, err := m.Select(SelectRequest{Model: "claude-opus-5"})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got.ID != "other" {
		t.Errorf("selected %q, want a fall back for the spent model", got.ID)
	}
	if m.Pinned() != "pinned" {
		t.Errorf("Pinned() = %q; only an account-wide exhaustion ends the pin", m.Pinned())
	}
}

func TestPinRejectsAnUnknownAccount(t *testing.T) {
	m := mgr(t, acct("a", 0))
	if err := m.Pin("nope"); err == nil {
		t.Error("Pin on an unknown id must fail rather than silently pin nothing")
	}
	if m.Pinned() != "" {
		t.Errorf("Pinned() = %q", m.Pinned())
	}
}

func TestUnpinRestoresNormalRouting(t *testing.T) {
	m := mgr(t, acct("ranked", 0), acct("pinned", 9))
	if err := m.Pin("pinned"); err != nil {
		t.Fatal(err)
	}
	m.Unpin()
	got, _ := m.Select(SelectRequest{})
	if got.ID != "ranked" {
		t.Errorf("selected %q, want normal priority order after Unpin", got.ID)
	}
}
