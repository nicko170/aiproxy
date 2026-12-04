package metrics

import (
	"context"
	"testing"
	"time"
)

func newTestIngester(t *testing.T) (*Store, *Ingester) {
	t.Helper()
	s, err := OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	ing := NewIngester(s, IngestOptions{})
	t.Cleanup(func() { ing.Close(); s.Close() })
	return s, ing
}

func cost(v int64) *int64 { return &v }

func reqSample(at int64, acct, session, model string, in int64, c int64) Sample {
	return Sample{
		StartedAt: at, AccountID: acct, Provider: "anthropic", Model: model,
		SessionID: session, Endpoint: "/v1/messages", Status: 200, Outcome: "ok",
		InputTokens: in, OutputTokens: 1, CacheReadTokens: 2, CacheWriteTokens: 3,
		CostMicros: cost(c),
	}
}

func flush(t *testing.T, ing *Ingester) {
	t.Helper()
	if err := ing.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
}

func TestRecordSessionUpsertKeepsFirstSeenAndLatestMetadata(t *testing.T) {
	s, ing := newTestIngester(t)
	ing.RecordSession(SessionInfo{SessionID: "s1", SeenAt: 1000, Cwd: "/a", Branch: "main", Project: "p", ProjectName: "p"})
	ing.RecordSession(SessionInfo{SessionID: "s1", SeenAt: 5000, Branch: "feat"})
	flush(t, ing)

	var first, last int64
	var cwd, branch, project string
	if err := s.DB().QueryRow(`SELECT first_seen, last_seen, cwd, branch, project FROM sessions WHERE session_id='s1'`).
		Scan(&first, &last, &cwd, &branch, &project); err != nil {
		t.Fatal(err)
	}
	if first != 1000 || last != 5000 {
		t.Errorf("first/last = %d/%d, want 1000/5000", first, last)
	}
	if cwd != "/a" || project != "p" {
		t.Errorf("cwd=%q project=%q: an empty later value must keep the earlier one", cwd, project)
	}
	if branch != "feat" {
		t.Errorf("branch = %q, want the latest (feat)", branch)
	}
}

func TestRecordSessionIgnoresEmptyID(t *testing.T) {
	s, ing := newTestIngester(t)
	ing.RecordSession(SessionInfo{SeenAt: 1000, Cwd: "/a"})
	flush(t, ing)
	var n int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sessions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("sessions rows = %d, want 0 for an empty session id", n)
	}
}

func TestActiveSessionsTotalsAndAccounts(t *testing.T) {
	_, ing := newTestIngester(t)
	ctx := context.Background()
	ing.Record(reqSample(1000, "a", "live", "opus", 10, 100))
	ing.Record(reqSample(2000, "b", "live", "opus", 20, 200))
	ing.Record(reqSample(3000, "b", "live", "haiku", 30, 300))
	ing.Record(reqSample(500, "a", "idle", "opus", 1, 1))
	ing.Record(reqSample(4000, "a", "", "opus", 1, 1)) // no session: never listed
	ing.RecordSession(SessionInfo{SessionID: "live", SeenAt: 3000, Project: "github.com/o/r", ProjectName: "o/r", Cwd: "/w"})
	flush(t, ing)

	got, err := ing.Store().ActiveSessions(ctx, 900)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SessionID != "live" {
		t.Fatalf("got %+v, want only the live session", got)
	}
	r := got[0]
	if r.FirstSeen != 1000 || r.LastSeen != 3000 || r.Requests != 3 || r.InputTokens != 60 || r.CostMicros != 600 {
		t.Errorf("totals = %+v", r)
	}
	if r.ProjectName != "o/r" || r.Cwd != "/w" {
		t.Errorf("metadata = %q %q", r.ProjectName, r.Cwd)
	}
	if len(r.Models) != 2 {
		t.Errorf("models = %v, want 2 distinct", r.Models)
	}
	if len(r.Accounts) != 2 {
		t.Fatalf("accounts = %+v, want a and b", r.Accounts)
	}
	byID := map[string]SessionAccountRow{}
	for _, a := range r.Accounts {
		byID[a.AccountID] = a
	}
	if b := byID["b"]; b.Requests != 2 || b.CostMicros != 500 || b.FirstAt != 2000 || b.LastAt != 3000 {
		t.Errorf("account b = %+v", b)
	}
}

func TestProjectSpendBackfillsWhenMetadataArrivesLate(t *testing.T) {
	_, ing := newTestIngester(t)
	ctx := context.Background()
	ing.Record(reqSample(1000, "a", "s1", "opus", 10, 100))
	ing.Record(reqSample(2000, "a", "s2", "opus", 10, 50))
	flush(t, ing)

	w := Window{From: 0, To: 10000}
	before, err := ing.Store().ProjectSpend(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 1 || before[0].Project != "" || before[0].CostMicros != 150 || before[0].Sessions != 2 {
		t.Fatalf("before = %+v, want everything unattributed", before)
	}

	// s1 resumes later and finally reveals its project.
	ing.RecordSession(SessionInfo{SessionID: "s1", SeenAt: 9000, Project: "github.com/o/r", ProjectName: "o/r"})
	flush(t, ing)

	after, err := ing.Store().ProjectSpend(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]ProjectRow{}
	for _, p := range after {
		got[p.Project] = p
	}
	if p := got["github.com/o/r"]; p.CostMicros != 100 || p.ProjectName != "o/r" || p.Sessions != 1 {
		t.Errorf("project row = %+v, want s1's earlier 100 backfilled", p)
	}
	if p := got[""]; p.CostMicros != 50 {
		t.Errorf("unattributed = %+v, want 50", p)
	}
	if after[0].Project != "github.com/o/r" {
		t.Errorf("order: %+v, want highest cost first", after)
	}
}

func TestPruneDeletesExpiredSessions(t *testing.T) {
	s, ing := newTestIngester(t)
	now := time.UnixMilli(100 * 24 * 3600 * 1000)
	old := now.Add(-48 * time.Hour).UnixMilli()
	ing.RecordSession(SessionInfo{SessionID: "old", SeenAt: old})
	ing.RecordSession(SessionInfo{SessionID: "new", SeenAt: now.UnixMilli()})
	flush(t, ing)

	if _, err := PruneOnce(context.Background(), s, now, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	var ids []string
	rows, err := s.DB().Query(`SELECT session_id FROM sessions`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	if len(ids) != 1 || ids[0] != "new" {
		t.Errorf("remaining = %v, want [new]", ids)
	}
}

// A request without safeguards yields a folder-based project key; it must not
// replace the remote-based key a richer request already established, or the
// session's whole history would jump between projects.
func TestRecordSessionKeepsTheBestProjectSource(t *testing.T) {
	s, ing := newTestIngester(t)
	ing.RecordSession(SessionInfo{SessionID: "s", SeenAt: 1, Project: "github.com/o/r", ProjectName: "o/r",
		Remote: "github.com/o/r", GitRoot: "/w/r", Cwd: "/w/r"})
	ing.RecordSession(SessionInfo{SessionID: "s", SeenAt: 2, Project: "/w/r", ProjectName: "r", Cwd: "/w/r"})
	flush(t, ing)
	var project, name string
	if err := s.DB().QueryRow(`SELECT project, project_name FROM sessions WHERE session_id='s'`).Scan(&project, &name); err != nil {
		t.Fatal(err)
	}
	if project != "github.com/o/r" || name != "o/r" {
		t.Errorf("project = %q (%q), want the remote-based key kept", project, name)
	}

	// A folder-only session that later reveals its remote upgrades.
	ing.RecordSession(SessionInfo{SessionID: "t", SeenAt: 1, Project: "/w/x", ProjectName: "x", Cwd: "/w/x"})
	ing.RecordSession(SessionInfo{SessionID: "t", SeenAt: 2, Project: "/w/x", ProjectName: "x", GitRoot: "/w/x", Cwd: "/w/x"})
	ing.RecordSession(SessionInfo{SessionID: "t", SeenAt: 3, Project: "github.com/o/x", ProjectName: "o/x", Remote: "github.com/o/x"})
	flush(t, ing)
	if err := s.DB().QueryRow(`SELECT project FROM sessions WHERE session_id='t'`).Scan(&project); err != nil {
		t.Fatal(err)
	}
	if project != "github.com/o/x" {
		t.Errorf("project = %q, want the upgrade to the remote key", project)
	}
}
