package proxy

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/nicko170/aiproxy/internal/account"
	"github.com/nicko170/aiproxy/internal/privacy"
	"github.com/nicko170/aiproxy/internal/provider"
	"github.com/nicko170/aiproxy/internal/view"
)

// ReservedPrefix is the control-plane namespace. Nothing under it is ever
// proxied, so a control route can never be shadowed by an upstream path and a
// future endpoint can never be silently forwarded to the provider.
const ReservedPrefix = "/_aiproxy"

// sessionHeader is how a client tags requests belonging to one conversation.
const sessionHeader = "x-claude-code-session-id"

// sessionCookie carries the browser's dashboard session. A cookie rather than
// a header because a browser cannot attach an x-api-key header to a top-level
// navigation, and rather than a query parameter because a credential in a URL
// lands in access logs and Referer headers.
const sessionCookie = "aiproxy_session"

// SessionValidator is the one thing the proxy needs from the dashboard's
// session store.
//
// Declared HERE, as an interface, rather than importing internal/web: the
// dependency runs router -> web, and reversing it for an auth check would make
// the two packages mutually dependent. A nil SessionValidator means no session
// auth is configured, which is the state of every caller that predates the
// dashboard.
type SessionValidator interface {
	Valid(token string) bool
}

// maxBodyBytes bounds a buffered request body. The body must be buffered so an
// attempt can be replayed on another account; the cap keeps a hostile or
// runaway client from exhausting memory.
const maxBodyBytes = 64 << 20 // 64 MiB

// IsLoopback reports whether an address is on the local machine.
func IsLoopback(addr string) bool {
	if addr == "" {
		return false
	}
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// Authorized gates access to the proxy. Loopback is exempt: the key exists to
// stop other machines on the network, not the operator's own tools. The compare
// is constant time so a wrong key leaks nothing about the right one.
func Authorized(remoteAddr, presentedKey, configuredKey string) bool {
	if configuredKey == "" {
		return true
	}
	if IsLoopback(remoteAddr) {
		return true
	}
	a, b := []byte(presentedKey), []byte(configuredKey)
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare(a, b) == 1
}

// authorizedRequest gates a request: a valid dashboard session, then a matching
// API key, then the loopback exemption.
//
// Session first because it is the cheapest positive answer for the dashboard,
// which is the only caller that has one. The pure Authorized below is left
// exactly as it was — four call sites depend on it and it is separately tested.
func authorizedRequest(o HandlerOptions, r *http.Request) bool {
	if o.Sessions != nil {
		if c, err := r.Cookie(sessionCookie); err == nil && o.Sessions.Valid(c.Value) {
			return true
		}
	}
	// The loopback exemption is for the operator's own tools. A request that
	// only LOOKS local is denied it and must present the key like any other.
	remote := r.RemoteAddr
	if !trustedLocal(r) {
		remote = ""
	}
	return Authorized(remote, r.Header.Get("x-api-key"), o.APIKey)
}

// forwardingHeaders are set by reverse proxies and tunnels. A request carrying
// one arrived from somewhere else and was relayed by a process on this host —
// Caddy, nginx, cloudflared, tailscale serve — so its loopback source address
// says nothing about who sent it. Local clients (Claude Code, Codex, curl) do
// not send them.
var forwardingHeaders = []string{"X-Forwarded-For", "Forwarded", "X-Real-Ip", "Cf-Connecting-Ip", "True-Client-Ip"}

// trustedLocal reports whether a request from a loopback address may use the
// loopback exemption. Three things disqualify it:
//
//   - a forwarding header: a same-host reverse proxy is relaying someone else;
//   - a Host that is a domain name: DNS rebinding points an attacker's domain
//     at 127.0.0.1, and the browser still sends that domain as the Host;
//   - a browser saying the request is cross-site (Sec-Fetch-Site, or an
//     Origin that is not this host): any page the operator has open can
//     otherwise POST to the control API.
func trustedLocal(r *http.Request) bool {
	for _, h := range forwardingHeaders {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	if !localHost(r.Host) {
		return false
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			return false
		}
	}
	return true
}

// localHost accepts an empty Host, an IP literal, or localhost. An IP literal
// cannot be rebound; a domain name can.
func localHost(host string) bool {
	if host == "" {
		return true
	}
	h := host
	if hh, _, err := net.SplitHostPort(host); err == nil {
		h = hh
	}
	h = strings.Trim(h, "[]")
	if net.ParseIP(h) != nil {
		return true
	}
	h = strings.ToLower(h)
	return h == "localhost" || strings.HasSuffix(h, ".localhost")
}

// ParseModel reads the top-level "model" field. Only the top level is decoded,
// so a megabyte of nested message content is never walked, and a "model" string
// appearing inside message text cannot be mistaken for the request's model.
func ParseModel(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return ""
	}
	raw, ok := fields["model"]
	if !ok {
		return ""
	}
	var model string
	if err := json.Unmarshal(raw, &model); err != nil {
		return ""
	}
	return model
}

// modelFamily is the text before a model name's first "-": "claude" for
// "claude-opus-5-5", "gpt" for "gpt-5-codex". It is what keeps a model
// override from crossing providers.
func modelFamily(model string) string {
	if i := strings.IndexByte(model, '-'); i >= 0 {
		return model[:i]
	}
	return model
}

// OverrideModel rewrites the request body's top-level "model" to override,
// reporting whether it did. It leaves the body alone when there is no
// override, when the client already asked for it, and when the requested
// model is in a different family: overriding to a Claude model must not
// drag Codex's gpt-* requests onto Anthropic with a body Anthropic cannot
// parse.
//
// Only the top level is decoded, so message content stays raw bytes, and HTML
// escaping is off so those bytes are not rewritten on the way back out.
func OverrideModel(body []byte, requested, override string) ([]byte, bool) {
	if override == "" || requested == "" || requested == override ||
		modelFamily(requested) != modelFamily(override) {
		return body, false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return body, false
	}
	enc, err := json.Marshal(override)
	if err != nil {
		return body, false
	}
	fields["model"] = enc
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(fields); err != nil {
		return body, false
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), true
}

// ModelMatches reports whether a blocklist pattern matches a model name.
// Patterns use shell globbing, e.g. "*fable*".
func ModelMatches(pattern, model string) bool {
	ok, err := path.Match(pattern, model)
	return err == nil && ok
}

// HandlerOptions configures the proxy handler.
type HandlerOptions struct {
	Attempter     *Attempter
	Manager       *account.Manager
	APIKey        string
	BlockedModels []string
	Log           *slog.Logger
	// OnResult receives every completed attempt. Stage 2 wires metrics here.
	OnResult func(Request, Result)
	// OnSession receives a session's context (project, folder, branch,
	// machine) at most once a minute per session, and never for a request
	// without a session id. Called on the request goroutine, so it must not
	// block: production hands it to the metrics ingester's non-blocking queue.
	OnSession func(sessionID string, at int64, c SessionContext)
	// Upstream is the base URL for passthrough paths (no account selection).
	Upstream string
	// PassthroughPrefixes are relayed with the client's own credential.
	PassthroughPrefixes []string
	// Dropped reports how many accounting samples have been discarded because
	// the ingester's buffer was full, so degradation is visible rather than
	// silent (spec §7.3). Nil is treated as always zero.
	Dropped func() int64
	// View backs the control API (spec §9): every handler under
	// ReservedPrefix's api/v1 tree is a thin adapter over View and contains no
	// aggregation logic of its own. A nil View is only safe when no test or
	// caller exercises a control route.
	View view.Source
	// Privacy redacts request bodies and restores responses. Nil disables the
	// whole path at zero cost.
	Privacy *privacy.Filter
	// Sessions authorizes browser dashboard requests. Nil disables the session
	// path entirely, leaving key-and-loopback behaviour byte for byte as it was.
	Sessions SessionValidator
	// Web serves the browser dashboard under the reserved prefix. Nil leaves
	// the prefix API-only, which is what every existing test expects.
	Web http.Handler
}

// proxyHandler buffers the request and hands it to the attempt loop.
//
// OnResult is wired onto the Attempter itself, once, here — NOT called after
// Do returns below. Do panics with http.ErrAbortHandler on a truncated relay,
// which unwinds straight past a call site here; the only place that survives
// that unwind is Do's own deferred block; see the defer in Do and the comment
// on Attempter.OnResult.
func proxyHandler(o HandlerOptions) http.HandlerFunc {
	if o.Attempter != nil {
		o.Attempter.OnResult = o.OnResult
		// Set here, not threaded through NewAttempter, for the same reason as
		// OnResult above: HandlerOptions is finalized after the Attempter is
		// constructed, and the attempter only ever needs to build a restorer
		// from a table the request already carries.
		o.Attempter.privacy = o.Privacy
	}
	sessions := newSessionTracker()
	return func(w http.ResponseWriter, r *http.Request) {
		// The reserved namespace is refused HERE, at the point of harm, rather
		// than only in the router. chi matches on r.URL.RawPath when it is set, so
		// any spelling that survives escaping unchanged — a percent-encoded
		// character in the prefix (/%5Faiproxy/...), a ..%2f traversal that
		// normalizes into it — misses the mounted subrouter, falls through to the
		// catch-all, and is forwarded to the provider with an ACCOUNT CREDENTIAL
		// attached. This is the second such door found; guarding the one place
		// that can do the damage means there is no third.
		if strings.HasPrefix(path.Clean(r.URL.Path), ReservedPrefix) {
			writeError(w, http.StatusNotFound, "not_found_error", "No such aiproxy endpoint")
			return
		}

		if !authorizedRequest(o, r) {
			writeError(w, http.StatusUnauthorized, "authentication_error", "Invalid proxy API key")
			return
		}

		// maxBodyBytes+1, so an over-limit body is DETECTABLE rather than
		// silently truncated. This used to read exactly maxBodyBytes and forward
		// whatever fitted: the client's request was quietly mutilated and sent
		// anyway, which was always wrong and became a leak the day the privacy
		// filter learned to pass non-JSON through. A truncated JSON body is
		// malformed, malformed parses as "not JSON", and "not JSON" is passed
		// upstream UNFILTERED — so padding a request past the cap was a way to
		// push the first 64 MiB, secrets included, straight to the provider even
		// under onScanFailure:closed. Refusing is correct whether or not the
		// filter is on: nothing good comes of forwarding half a request.
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "Could not read request body")
			return
		}
		if len(body) > maxBodyBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error",
				fmt.Sprintf("Request body exceeds aiproxy's %d MiB limit.", maxBodyBytes>>20))
			return
		}

		req := Request{
			Method:    r.Method,
			Path:      r.URL.RequestURI(),
			Header:    r.Header.Clone(),
			Body:      body,
			Model:     ParseModel(body),
			SessionID: r.Header.Get(sessionHeader),
		}

		// The override runs before the blocklist so the blocklist judges the
		// model that would actually be sent upstream. Read per request from
		// the Manager, which is what makes the setting live.
		if o.Manager != nil {
			if override := o.Manager.ModelOverride(); override != "" {
				if rewritten, ok := OverrideModel(req.Body, req.Model, override); ok {
					o.Log.Debug("model overridden", "requested", req.Model, "model", override)
					req.RequestedModel = req.Model
					req.Model = override
					req.Body = rewritten
				}
			}
		}

		// Routing rules read the client's own body, so this sits ahead of the
		// privacy filter: redaction may rewrite the very text a rule matches.
		if o.Manager != nil {
			req.Route = o.Manager.Classify(req.SessionID, req.Body)
		}

		// Also ahead of the privacy filter, for the same reason: the paths and
		// branch read here are exactly what redaction might rewrite.
		if o.OnSession != nil && req.SessionID != "" {
			if now := time.Now(); sessions.due(req.SessionID, now) {
				o.OnSession(req.SessionID, now.UnixMilli(), ExtractSessionContext(req.Body, r.Header))
			}
		}

		if req.Model != "" {
			for _, pattern := range o.BlockedModels {
				if !ModelMatches(pattern, req.Model) {
					continue
				}
				o.Log.Info("refused blocked model", "model", req.Model, "pattern", pattern)
				writeError(w, http.StatusBadRequest, "invalid_request_error",
					"Model \""+req.Model+"\" is blocked by aiproxy (matched \""+pattern+"\").")
				if o.OnResult != nil {
					// StartedAt must be stamped, TTFBMS must be -1, and the outcome
					// must say "blocked". Left at their zero values this row landed
					// at started_at=0: invisible to every window query, aggregated
					// into bucket 0, deleted by the first prune, and contributing a
					// spurious 0 ms to the TTFB percentile that spec §2.1 exists to
					// make observable — while reporting a refusal as "ok".
					// -1 is the package's established "no first byte was produced"
					// sentinel, which the percentile queries already exclude.
					o.OnResult(req, Result{
						Status:    http.StatusBadRequest,
						Outcome:   provider.OutcomeBlocked,
						StartedAt: time.Now().UnixMilli(),
						TTFBMS:    -1,
					})
				}
				return
			}
		}

		// Redact ONCE, here. Not inside the attempt loop: Attempter replays
		// req.Body on every retry and RewriteBody rewrites it per attempt for
		// model mapping, so redacting there would mint different placeholders on
		// a retry — breaking the prompt cache and leaving the restore table
		// describing a body that was never sent.
		//
		// After the blocked-model check, so routing decisions are made on the
		// client's own values.
		if o.Privacy != nil {
			redacted, table, err := o.Privacy.Redact(r.Context(), req.Body)
			switch {
			case err == nil:
				req.Body = redacted
				req.Restore = table
			case o.Privacy.OnScanFailure() == privacy.Closed:
				o.Log.Error("privacy filter failed; refusing the request", "err", err)
				// 503 when the model is simply not installed or would not load,
				// 500 when a scan went wrong. The distinction is the difference
				// between "run aiproxy privacy install" and "file a bug", and
				// collapsing both into 500 sends the operator to the wrong one.
				status, msg := http.StatusInternalServerError,
					"aiproxy could not scan this request for sensitive data and is configured to fail closed."
				if errors.Is(err, privacy.ErrModelUnavailable) {
					status, msg = http.StatusServiceUnavailable,
						"aiproxy's privacy model is not available. Run \"aiproxy privacy install\", or disable privacy.ner in config."
				}
				writeError(w, status, "api_error", msg)
				if o.OnResult != nil {
					// Same reasoning as the blocked-model refusal above: a
					// refusal that reports no result produces no metrics row and
					// no Activity entry, so the operator sees a 5xx at the client
					// and nothing whatsoever on the proxy. StartedAt must be
					// stamped and TTFBMS must be -1 for the same reasons given
					// there. OutcomeAdmissionError is the established verdict for
					// a local failure before any request was sent, which is
					// exactly what this is.
					o.OnResult(req, Result{
						Status:    status,
						Outcome:   provider.OutcomeAdmissionError,
						StartedAt: time.Now().UnixMilli(),
						TTFBMS:    -1,
					})
				}
				return
			default:
				// The request goes upstream with NO filtering. Filter.Redact has
				// already recorded the error and incremented SentUnfiltered, so
				// Status and the TUI both show it — property 7 is what stops this
				// being indistinguishable from "scanned, found nothing".
				//
				// Note that Redact returns on the FIRST detector error and
				// discards every replacement it had already made, so under open
				// even Tier 1's findings are lost when the model tier fails. That
				// is deliberate: a partially redacted body is a body whose
				// restore table describes something other than what was sent.
				o.Log.Warn("privacy filter failed; sending unfiltered", "err", err)
			}
		}

		// The result is reported to o.OnResult from inside Do itself (see above),
		// including on the panic path, so nothing further happens with the return
		// value here.
		o.Attempter.Do(r.Context(), w, req)
	}
}

// DefaultPassthroughPrefixes are upstream paths bound to the CLIENT's own paired
// identity rather than to a rotated account. Injecting one of our credentials
// here gets refused upstream and the client quietly loses the feature, so these
// relay transparently: the client's headers survive, no account is selected, and
// the body is streamed rather than buffered (some are long-poll channels that
// withhold response headers for minutes).
var DefaultPassthroughPrefixes = []string{
	"/v1/code/",
	"/api/oauth/files/",
	"/api/oauth/file_upload",
	"/v1/oauth/token",
}

func passthroughHandler(o HandlerOptions) http.HandlerFunc {
	upstream := strings.TrimSuffix(o.Upstream, "/")
	client := &http.Client{
		// Client.Timeout is left unset, which really does mean "no timeout" for
		// the overall request/response. But a zero TransportOptions is NOT the
		// same thing: NewTransport applies its own 120s ResponseHeaderTimeout
		// default, which would sever exactly the long-poll channels this comment
		// used to claim were unbounded (§4.6 — the client keeps the request open
		// indefinitely and upstream may withhold response headers for minutes).
		// DisableResponseHeaderTimeout turns that default off instead of merely
		// raising it, so this path is genuinely unbounded end to end.
		Transport: NewTransport(TransportOptions{DisableResponseHeaderTimeout: true}),
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !authorizedRequest(o, r) {
			writeError(w, http.StatusUnauthorized, "authentication_error", "Invalid proxy API key")
			return
		}

		out, err := http.NewRequestWithContext(r.Context(), r.Method, upstream+r.URL.RequestURI(), r.Body)
		if err != nil {
			writeError(w, http.StatusBadGateway, "proxy_error", "Could not build upstream request")
			return
		}
		for k, vs := range r.Header {
			lk := strings.ToLower(k)
			// Authorization is deliberately NOT stripped: carrying the client's
			// own credential is the entire purpose of this path.
			//
			// x-api-key IS stripped, exactly as on the account path. It
			// authenticates the client to US, and a user who follows the obvious
			// setup — ANTHROPIC_API_KEY set to their aiproxy key — would otherwise
			// ship that key to api.anthropic.com on every passthrough request.
			if hopByHop[lk] || lk == "accept-encoding" || lk == "x-api-key" {
				continue
			}
			for _, v := range vs {
				out.Header.Add(k, v)
			}
		}
		out.ContentLength = r.ContentLength

		res, err := client.Do(out)
		if err != nil {
			o.Log.Warn("passthrough failed", "path", r.URL.Path, "err", err)
			writeError(w, http.StatusBadGateway, "proxy_error", "Upstream unreachable")
			return
		}
		defer res.Body.Close()

		for k, vs := range res.Header {
			if connectionSpecific[strings.ToLower(k)] {
				continue
			}
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(res.StatusCode)
		n, relayErr := Relay(r.Context(), w, res.Body, RelayOptions{BodyIdle: 0}) // 0 takes the default
		if relayErr != nil && !errors.Is(relayErr, context.Canceled) {
			o.Log.Warn("passthrough relay ended early", "path", r.URL.Path, "err", relayErr, "bytes", n)
			// Same treatment as the account path: returning normally would let
			// net/http finish the chunked body cleanly, and a client cannot tell
			// a cleanly-finished truncated stream from a complete one.
			panic(http.ErrAbortHandler)
		}
	}
}

func writeError(w http.ResponseWriter, status int, errType, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": errType, "message": msg},
	})
}
