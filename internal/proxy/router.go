package proxy

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// NewRouter assembles the listener's routes: the reserved control-plane prefix
// first, then a catch-all that proxies everything else upstream.
func NewRouter(o HandlerOptions) http.Handler {
	r := chi.NewRouter()
	// Recoverer keeps one panicking request from taking the process down with
	// every other in-flight session. It re-panics http.ErrAbortHandler rather
	// than converting it to a 500, which is what lets the relay sever a
	// truncated stream instead of finishing it cleanly.
	r.Use(middleware.Recoverer)
	r.Use(middleware.RequestID)

	// One registry per router: the three login routes below all close over
	// it (see login_sessions.go).
	loginSessions := newLoginSessionRegistry()

	r.Route(ReservedPrefix, func(cp chi.Router) {
		// Spec §9: every method on view.Source has exactly one route here,
		// enforced by TestEveryViewSourceMethodHasAControlRoute. Each handler is
		// a thin adapter over o.View and does no aggregation of its own.
		cp.Get("/api/v1/status", statusHandler(o))
		cp.Get("/api/v1/accounts", accountsHandler(o))
		cp.Get("/api/v1/usage", usageHandler(o))
		cp.Get("/api/v1/totals", totalsHandler(o))
		cp.Get("/api/v1/latency", latencyHandler(o))
		cp.Get("/api/v1/quota/history", quotaHistoryHandler(o))
		cp.Get("/api/v1/events", eventsHandler(o))
		cp.Post("/api/v1/accounts/{id}/enabled", setAccountEnabledHandler(o))
		cp.Post("/api/v1/accounts/{id}/priority", setAccountPriorityHandler(o))
		cp.Post("/api/v1/accounts/{id}/group", setAccountGroupHandler(o))
		cp.Delete("/api/v1/accounts/{id}", removeAccountHandler(o))
		cp.Get("/api/v1/settings", settingsHandler(o))
		cp.Post("/api/v1/settings", updateSettingsHandler(o))
		cp.Post("/api/v1/accounts/pin", pinAccountHandler(o))
		cp.Post("/api/v1/probe", probeNowHandler(o))
		cp.Post("/api/v1/update", applyUpdateHandler(o))
		cp.Post("/api/v1/accounts/import", importCredentialsHandler(o))
		cp.Get("/api/v1/sessions", sessionsHandler(o))
		cp.Get("/api/v1/projects", projectSpendHandler(o))
		cp.Post("/api/v1/sessions/{id}/account", moveSessionHandler(o))

		// Login is the one view.Source method served by more than a single
		// 1:1 route: "begin" is its mapped route (view.Source.Login), while
		// submit-code and poll exist only here, synthesizing the pollable
		// shape a raw provider.LoginSession's channel cannot take across
		// HTTP (see login_sessions.go). TestEveryViewSourceMethodHasAControlRoute
		// only requires Login's own route to exist, not these two.
		cp.Post("/api/v1/accounts/login", loginBeginHandler(o, loginSessions))
		cp.Post("/api/v1/accounts/login/{sessionId}/code", loginSubmitCodeHandler(o, loginSessions))
		cp.Get("/api/v1/accounts/login/{sessionId}", loginPollHandler(o, loginSessions))
		cp.Delete("/api/v1/accounts/login/{sessionId}", loginCancelHandler(o, loginSessions))

		// The dashboard mounts INSIDE the reserved prefix, as a sibling of the
		// API routes rather than by relaxing cp.NotFound. That handler exists so
		// a future control path can never fall through to the upstream, and an
		// unknown path under the prefix must stay a 404.
		if o.Web != nil {
			// The bare prefix also lands on "/". Stripped, it is an empty path,
			// and ServeMux "cleans" that with a redirect to the SERVER root —
			// which is the proxy, not the dashboard. Redirect it here instead.
			dashboard := http.StripPrefix(ReservedPrefix, o.Web)
			cp.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == ReservedPrefix {
					http.Redirect(w, r, ReservedPrefix+"/", http.StatusMovedPermanently)
					return
				}
				dashboard.ServeHTTP(w, r)
			})
			cp.Handle("/assets/*", http.StripPrefix(ReservedPrefix, o.Web))
			cp.Handle("/api/v1/session", http.StripPrefix(ReservedPrefix, o.Web))
		}

		// Anything else under the reserved prefix is a 404, never a proxied
		// request: a future control route must not be answerable by the upstream.
		cp.NotFound(func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusNotFound, "not_found_error", "No such aiproxy endpoint")
		})
		// MethodNotAllowed must be set HERE as well, not only on the parent. chi
		// propagates the parent's handler into an already-mounted subrouter that
		// has none of its own, so with only the parent's set — which is the proxy
		// catch-all — a wrong method on a real control path (POST
		// /_aiproxy/api/v1/status) is forwarded upstream with an account
		// credential injected and answered by the provider.
		cp.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error",
				"Method not allowed on this aiproxy endpoint")
		})
	})

	if o.Upstream != "" {
		pt := passthroughHandler(o)
		for _, prefix := range o.PassthroughPrefixes {
			// Register both the bare path and its subtree: a prefix like
			// "/api/oauth/file_upload" is itself a valid endpoint, while
			// "/v1/code/" only ever appears with more path after it.
			r.Handle(strings.TrimSuffix(prefix, "/"), pt)
			r.Handle(strings.TrimSuffix(prefix, "/")+"/*", pt)
		}
	}

	// Answered locally, not relayed: the union of every account's catalogue is
	// something no single upstream can produce.
	r.Get("/v1/models", modelsHandler(o))

	r.NotFound(proxyHandler(o))
	r.MethodNotAllowed(proxyHandler(o))
	return r
}
