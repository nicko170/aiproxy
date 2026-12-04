package proxy

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nicko170/aiproxy/internal/testutil"
)

// claudeCodeBody is trimmed from a real claude-cli 2.1.336 request: the fields
// sessions read, in the places they actually arrive.
const claudeCodeBody = `{
  "model": "claude-opus-5-5",
  "system": [{"type":"text","text":"You are a Claude agent.\n - Primary working directory: /ignored/when/safeguards/present\n"}],
  "messages": [{"role":"user","content":"hi"}],
  "metadata": {"user_id": "{\"device_id\":\"ec39f212411f2164\",\"account_uuid\":\"\",\"session_id\":\"7ee3b5f4\"}"},
  "safeguards": [{"type":"dangerous_tool_use","classifier_context":{
    "v":1,"platform":"macos","live_cwd":"/Users/n/code/aiproxy/internal",
    "git_state":{"cwd":"/Users/n/code/aiproxy/internal","root":"/Users/n/code/aiproxy","branch":"main",
      "visibility":{"origin":{"host":"github.com","remote":"nicko170/aiproxy","visibility":"unknown"}}}
  }}]
}`

func ccHeader() http.Header {
	h := http.Header{}
	h.Set("User-Agent", "claude-cli/2.1.336 (external, cli)")
	return h
}

func TestExtractSessionContextFromClaudeCode(t *testing.T) {
	got := ExtractSessionContext([]byte(claudeCodeBody), ccHeader())
	want := SessionContext{
		Cwd: "/Users/n/code/aiproxy/internal", GitRoot: "/Users/n/code/aiproxy", Branch: "main",
		Remote: "github.com/nicko170/aiproxy", DeviceID: "ec39f212411f2164", ClientVersion: "2.1.336",
	}
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	key, name := got.Project()
	if key != "github.com/nicko170/aiproxy" || name != "nicko170/aiproxy" {
		t.Errorf("Project() = %q, %q", key, name)
	}
}

func TestExtractSessionContextFallsBackToSystemPrompt(t *testing.T) {
	body := `{"system":"intro\n - Primary working directory: /x/y\n - Is a git repository: false","messages":[]}`
	got := ExtractSessionContext([]byte(body), http.Header{})
	if got.Cwd != "/x/y" {
		t.Fatalf("cwd = %q, want /x/y", got.Cwd)
	}
	if key, name := got.Project(); key != "/x/y" || name != "y" {
		t.Errorf("Project() = %q, %q, want the cwd and its base name", key, name)
	}
}

func TestExtractSessionContextFallsBackToFirstMessage(t *testing.T) {
	body := `{"system":[{"type":"text","text":"no env here"}],"messages":[{"role":"user","content":[
	  {"type":"text","text":"<system-reminder>\n# Environment\n - Primary working directory: /m/n\n</system-reminder>"},
	  {"type":"text","text":"hi"}]}]}`
	if got := ExtractSessionContext([]byte(body), http.Header{}); got.Cwd != "/m/n" {
		t.Errorf("cwd = %q, want /m/n from the first message", got.Cwd)
	}
}

// Real claude-cli 2.1.336 shape: the environment block arrives in a
// role:"system" message after the first user message.
func TestExtractSessionContextFindsEnvInSystemRoleMessage(t *testing.T) {
	body := `{"system":"x","messages":[
	  {"role":"user","content":[{"type":"text","text":"<system-reminder>gitStatus</system-reminder>"}]},
	  {"role":"system","content":[{"type":"text","text":"# Environment\n - Primary working directory: /p/q\n - Is a git repository: true"}]}]}`
	if got := ExtractSessionContext([]byte(body), http.Header{}); got.Cwd != "/p/q" {
		t.Errorf("cwd = %q, want /p/q from the system-role message", got.Cwd)
	}
}

func TestSessionContextProjectPrefersGitRootWithoutRemote(t *testing.T) {
	c := SessionContext{Cwd: "/r/sub", GitRoot: "/r"}
	if key, name := c.Project(); key != "/r" || name != "r" {
		t.Errorf("Project() = %q, %q, want /r, r", key, name)
	}
	if key, name := (SessionContext{}).Project(); key != "" || name != "" {
		t.Errorf("empty context Project() = %q, %q, want empty", key, name)
	}
}

func TestExtractSessionContextToleratesGarbage(t *testing.T) {
	for _, body := range []string{``, `not json`, `[1,2]`, `{"safeguards":"nope","metadata":{"user_id":42}}`} {
		if got := ExtractSessionContext([]byte(body), http.Header{}); got != (SessionContext{}) {
			t.Errorf("body %q: got %+v, want zero", body, got)
		}
	}
}

func TestSessionTrackerRateLimitsPerSession(t *testing.T) {
	tr := newSessionTracker()
	t0 := time.Unix(1000, 0)
	if !tr.due("s", t0) {
		t.Fatal("first sight must be due")
	}
	if tr.due("s", t0.Add(30*time.Second)) {
		t.Error("due again within 60s")
	}
	if !tr.due("other", t0.Add(30*time.Second)) {
		t.Error("a different session must be due")
	}
	if !tr.due("s", t0.Add(61*time.Second)) {
		t.Error("not due after 60s")
	}
	tr.due("fresh", t0.Add(25*time.Hour))
	if _, ok := tr.last["s"]; ok {
		t.Error("a session idle 24h must be forgotten")
	}
}

func TestHandlerReportsSessionContextOncePerMinute(t *testing.T) {
	type call struct {
		id string
		c  SessionContext
	}
	var mu sync.Mutex
	var calls []call
	h := newRouterHarness(t, func(o *HandlerOptions) {
		o.OnSession = func(id string, at int64, c SessionContext) {
			mu.Lock()
			calls = append(calls, call{id, c})
			mu.Unlock()
		}
	}, testutil.Script{Status: 200, Body: `{}`}, testutil.Script{Status: 200, Body: `{}`}, testutil.Script{Status: 200, Body: `{}`})

	send := func(session string) {
		req, _ := http.NewRequest("POST", h.srv.URL+"/v1/messages", strings.NewReader(claudeCodeBody))
		if session != "" {
			req.Header.Set(sessionHeader, session)
		}
		req.Header.Set("User-Agent", "claude-cli/2.1.336 (external, cli)")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	send("s1")
	send("s1")
	send("")

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("OnSession calls = %d, want 1 (once per minute, never without a session id)", len(calls))
	}
	if calls[0].id != "s1" || calls[0].c.Branch != "main" || calls[0].c.ClientVersion != "2.1.336" {
		t.Errorf("call = %+v", calls[0])
	}
}
