package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

// SessionContext is what a Claude Code request says about where its session is
// running. Every field is optional: none of it is a documented contract, so a
// client that sends less (an older or newer CLI, a subagent, another tool)
// yields empty strings, never an error.
type SessionContext struct {
	Cwd           string
	GitRoot       string
	Branch        string
	Remote        string // host/owner/repo
	DeviceID      string
	ClientVersion string
}

// Project names the project a session belongs to: the git remote when known,
// so worktrees and clones on other machines roll up together, else the git
// root, else the working directory. name is the short form for display.
func (c SessionContext) Project() (key, name string) {
	switch {
	case c.Remote != "":
		name = c.Remote
		if i := strings.IndexByte(name, '/'); i >= 0 && strings.Contains(name[i+1:], "/") {
			name = name[i+1:] // github.com/owner/repo -> owner/repo
		}
		return c.Remote, name
	case c.GitRoot != "":
		return c.GitRoot, path.Base(c.GitRoot)
	case c.Cwd != "":
		return c.Cwd, path.Base(c.Cwd)
	}
	return "", ""
}

// ccBody is the slice of a Claude Code request body sessions read. The rest of
// a multi-megabyte body is skipped by the decoder rather than materialised.
type ccBody struct {
	System     json.RawMessage `json:"system"`
	Messages   json.RawMessage `json:"messages"`
	Metadata   json.RawMessage `json:"metadata"`
	Safeguards json.RawMessage `json:"safeguards"`
}

type ccSafeguard struct {
	ClassifierContext *struct {
		LiveCwd  string `json:"live_cwd"`
		GitState *struct {
			Root       string `json:"root"`
			Branch     string `json:"branch"`
			Visibility *struct {
				Origin *struct {
					Host   string `json:"host"`
					Remote string `json:"remote"`
				} `json:"origin"`
			} `json:"visibility"`
		} `json:"git_state"`
	} `json:"classifier_context"`
}

// ExtractSessionContext reads session context from a request. It never fails:
// whatever cannot be read is left empty.
func ExtractSessionContext(body []byte, h http.Header) SessionContext {
	var c SessionContext
	c.ClientVersion = clientVersion(h.Get("User-Agent"))

	var b ccBody
	if json.Unmarshal(body, &b) != nil {
		return SessionContext{ClientVersion: c.ClientVersion}
	}

	var guards []ccSafeguard
	if json.Unmarshal(b.Safeguards, &guards) == nil {
		for _, g := range guards {
			cc := g.ClassifierContext
			if cc == nil {
				continue
			}
			c.Cwd = cc.LiveCwd
			if gs := cc.GitState; gs != nil {
				c.GitRoot, c.Branch = gs.Root, gs.Branch
				if v := gs.Visibility; v != nil && v.Origin != nil && v.Origin.Remote != "" {
					c.Remote = v.Origin.Remote
					if v.Origin.Host != "" {
						c.Remote = v.Origin.Host + "/" + v.Origin.Remote
					}
				}
			}
			break
		}
	}
	if c.Cwd == "" {
		c.Cwd = workingDirFromText(b.System)
	}
	if c.Cwd == "" {
		c.Cwd = workingDirFromMessages(b.Messages)
	}

	// metadata.user_id is itself a JSON document encoded as a string.
	var meta struct {
		UserID string `json:"user_id"`
	}
	if json.Unmarshal(b.Metadata, &meta) == nil && meta.UserID != "" {
		var uid struct {
			DeviceID string `json:"device_id"`
		}
		if json.Unmarshal([]byte(meta.UserID), &uid) == nil {
			c.DeviceID = uid.DeviceID
		}
	}
	return c
}

// clientVersion is the version in "claude-cli/2.1.336 (external, cli)".
func clientVersion(ua string) string {
	const prefix = "claude-cli/"
	i := strings.Index(ua, prefix)
	if i < 0 {
		return ""
	}
	v := ua[i+len(prefix):]
	if j := strings.IndexAny(v, " ("); j >= 0 {
		v = v[:j]
	}
	return v
}

var primaryDirMarker = []byte("Primary working directory: ")

// envScanMessages bounds how many leading messages are searched for the
// environment block.
const envScanMessages = 4

// workingDirFromMessages reads the working directory from the first few
// messages. Current clients put the environment block in a role:"system"
// message near the start of the conversation rather than in the system prompt.
// Elements are streamed and only one carrying the marker is decoded, so a long
// history costs a scan, not a parse.
func workingDirFromMessages(raw json.RawMessage) string {
	if len(raw) == 0 || !bytes.Contains(raw, primaryDirMarker) {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return ""
	}
	for i := 0; i < envScanMessages && dec.More(); i++ {
		var elem json.RawMessage
		if dec.Decode(&elem) != nil {
			return ""
		}
		if !bytes.Contains(elem, primaryDirMarker) {
			continue
		}
		var m struct {
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(elem, &m) == nil {
			if dir := workingDirFromText(m.Content); dir != "" {
				return dir
			}
		}
	}
	return ""
}

// workingDirFromText finds the environment block's working directory in
// content given as a string or as an array of text blocks.
func workingDirFromText(raw json.RawMessage) string {
	if len(raw) == 0 || !bytes.Contains(raw, primaryDirMarker) {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		var blocks []struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &blocks) != nil {
			return ""
		}
		var sb strings.Builder
		for _, bl := range blocks {
			sb.WriteString(bl.Text)
			sb.WriteByte('\n')
		}
		text = sb.String()
	}
	i := strings.Index(text, string(primaryDirMarker))
	if i < 0 {
		return ""
	}
	line := text[i+len(primaryDirMarker):]
	if j := strings.IndexByte(line, '\n'); j >= 0 {
		line = line[:j]
	}
	return strings.TrimSpace(line)
}

const (
	sessionExtractEvery = time.Minute
	sessionForgetAfter  = 24 * time.Hour
	sessionPruneEvery   = 10 * time.Minute
)

// sessionTracker rate-limits context extraction to once a minute per session,
// so a busy session costs one body decode a minute rather than one per request.
type sessionTracker struct {
	mu        sync.Mutex
	last      map[string]time.Time
	lastPrune time.Time
}

func newSessionTracker() *sessionTracker {
	return &sessionTracker{last: map[string]time.Time{}}
}

// due reports whether id should be extracted now, and if so records it.
func (t *sessionTracker) due(id string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Sub(t.lastPrune) >= sessionPruneEvery {
		for k, at := range t.last {
			if now.Sub(at) >= sessionForgetAfter {
				delete(t.last, k)
			}
		}
		t.lastPrune = now
	}
	if at, ok := t.last[id]; ok && now.Sub(at) < sessionExtractEvery {
		return false
	}
	t.last[id] = now
	return true
}
