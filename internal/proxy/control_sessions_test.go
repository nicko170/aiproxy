package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nicko170/aiproxy/internal/metrics"
	"github.com/nicko170/aiproxy/internal/testutil"
	"github.com/nicko170/aiproxy/internal/view"
)

func seedSession(t *testing.T, ms *metrics.Store, at int64) {
	t.Helper()
	ing := metrics.NewIngester(ms, metrics.IngestOptions{})
	defer ing.Close()
	c := int64(1234)
	ing.Record(metrics.Sample{
		StartedAt: at, AccountID: "acct-0", Provider: "anthropic", Model: "claude-opus-5-5",
		SessionID: "sess-1", Status: 200, Outcome: "ok", InputTokens: 10, CostMicros: &c,
	})
	ing.RecordSession(metrics.SessionInfo{
		SessionID: "sess-1", SeenAt: at, Project: "github.com/o/r", ProjectName: "o/r",
		Cwd: "/w/r", Branch: "main",
	})
	if err := ing.Flush(); err != nil {
		t.Fatal(err)
	}
}

func getJSON(t *testing.T, url string, into any) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("GET %s = %d: %s", url, res.StatusCode, b)
	}
	if err := json.NewDecoder(res.Body).Decode(into); err != nil {
		t.Fatal(err)
	}
}

func postMove(t *testing.T, h *routerHarness, session, account string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+ReservedPrefix+"/api/v1/sessions/"+session+"/account",
		strings.NewReader(fmt.Sprintf(`{"accountId":%q}`, account)))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode
}

func TestControlAPISessionsListMoveAndProjects(t *testing.T) {
	h := newRouterHarness(t, nil, testutil.Script{Status: 200, Body: `{}`})
	now := time.Now().UnixMilli()
	seedSession(t, h.ms, now-1000)

	var sessions []view.Session
	getJSON(t, h.srv.URL+ReservedPrefix+"/api/v1/sessions", &sessions)
	if len(sessions) != 1 {
		t.Fatalf("sessions = %+v", sessions)
	}
	s := sessions[0]
	if s.ID != "sess-1" || s.ProjectName != "o/r" || s.Branch != "main" || s.AccountID != "acct-0" || s.CostMicros != 1234 {
		t.Errorf("session = %+v", s)
	}
	if s.MovedTo != "" {
		t.Errorf("movedTo = %q before any move", s.MovedTo)
	}

	if code := postMove(t, h, "sess-1", "acct-0"); code != 200 {
		t.Fatalf("move status = %d", code)
	}
	getJSON(t, h.srv.URL+ReservedPrefix+"/api/v1/sessions", &sessions)
	if sessions[0].MovedTo != "acct-0" {
		t.Errorf("movedTo = %q after move", sessions[0].MovedTo)
	}
	if code := postMove(t, h, "sess-1", ""); code != 200 {
		t.Fatalf("clear status = %d", code)
	}
	if _, moved := h.mgr.SessionPlacement("sess-1"); moved != "" {
		t.Errorf("move not cleared: %q", moved)
	}
	if code := postMove(t, h, "sess-1", "nope"); code != http.StatusNotFound {
		t.Errorf("unknown account status = %d, want 404", code)
	}
	if err := h.mgr.SetEnabled("acct-0", false); err != nil {
		t.Fatal(err)
	}
	if code := postMove(t, h, "sess-1", "acct-0"); code != http.StatusConflict {
		t.Errorf("move to a disabled account = %d, want 409", code)
	}

	var projects []view.ProjectSpend
	getJSON(t, fmt.Sprintf("%s%s/api/v1/projects?from=%d&to=%d", h.srv.URL, ReservedPrefix, now-3600e3, now+1000), &projects)
	if len(projects) != 1 || projects[0].Project != "github.com/o/r" || projects[0].CostMicros != 1234 || projects[0].Sessions != 1 {
		t.Errorf("projects = %+v", projects)
	}

	res, err := http.Get(h.srv.URL + ReservedPrefix + "/api/v1/projects")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("projects without a window = %d, want 400", res.StatusCode)
	}
}

func TestControlAPISessionsEmptyIsArray(t *testing.T) {
	h := newRouterHarness(t, nil, testutil.Script{Status: 200, Body: `{}`})
	res, err := http.Get(h.srv.URL + ReservedPrefix + "/api/v1/sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if strings.TrimSpace(string(b)) != "[]" {
		t.Errorf("body = %s, want []", b)
	}
}
