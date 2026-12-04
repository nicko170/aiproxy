import { api, el, registerScreen, startPolling } from "../app.js";
import { formatTokens, formatCostMicros } from "../chart.js";

const WINDOWS = { "24h": 86400e3, "7d": 7 * 86400e3, "30d": 30 * 86400e3 };

function readWindow() {
  const q = new URLSearchParams(location.hash.split("?")[1] || "");
  return WINDOWS[q.get("window")] ? q.get("window") : "24h";
}

function ago(ms) {
  const d = Date.now() - ms;
  if (d < 60e3) return "now";
  if (d < 3600e3) return `${Math.floor(d / 60e3)}m ago`;
  if (d < 86400e3) return `${Math.floor(d / 3600e3)}h ago`;
  return `${Math.floor(d / 86400e3)}d ago`;
}

// tailPath keeps the end of a path, which is the part that identifies it.
function tailPath(p, n = 48) {
  if (!p) return "-";
  return p.length <= n ? p : "…" + p.slice(p.length - n + 1);
}

function clock(ms) {
  return ms ? new Date(ms).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "-";
}

// groupSessions groups live sessions by project; projects with the most spend
// in the window come first and unattributed sessions always last.
function groupSessions(sessions, projects) {
  const spend = new Map(projects.map((p) => [p.project, p]));
  const groups = new Map();
  for (const s of sessions) {
    if (!groups.has(s.project)) {
      groups.set(s.project, { key: s.project, name: s.projectName || spend.get(s.project)?.projectName || s.project, sessions: [] });
    }
    groups.get(s.project).sessions.push(s);
  }
  return [...groups.values()]
    .map((g) => ({ ...g, spend: spend.get(g.key)?.costMicros || 0 }))
    .sort((a, b) => (a.key === "") - (b.key === "") || b.spend - a.spend);
}

registerScreen("sessions", {
  title: "Sessions",
  async mount(root) {
    const win = readWindow();
    const open = new Set(); // "p:<project>" and "s:<session id>" currently expanded
    const closedProjects = new Set(); // projects start open; this tracks the ones closed
    const errors = new Map(); // session id -> move error
    let labels = new Map(), accounts = [], sessions = [], projects = [];

    const summary = el("p", { class: "muted" }, "Loading…");
    const list = el("div", { class: "sessions" });
    const expandAll = el("button", { onclick: () => toggleAll() }, "Expand all");
    const toolbar = el("div", { class: "toolbar" },
      el("div", { class: "segmented", role: "group", "aria-label": "spend window" },
        Object.keys(WINDOWS).map((w) => el("button", {
          class: w === win ? "on" : "", "aria-pressed": w === win,
          onclick: () => { location.hash = `#/sessions?window=${w}`; },
        }, w))),
      expandAll);
    root.replaceChildren(el("h2", {}, "Sessions"), toolbar, summary, list);

    function allOpen() {
      return sessions.length > 0 && closedProjects.size === 0 && sessions.every((s) => open.has("s:" + s.id));
    }

    function toggleAll() {
      const close = allOpen();
      open.clear(); closedProjects.clear();
      for (const g of groupSessions(sessions, projects)) {
        if (close) closedProjects.add(g.key);
        else for (const s of g.sessions) open.add("s:" + s.id);
      }
      draw();
    }

    async function move(s, accountId) {
      errors.delete(s.id);
      try {
        await api(`/sessions/${encodeURIComponent(s.id)}/account`, { method: "POST", body: JSON.stringify({ accountId }) });
      } catch (e) { errors.set(s.id, e.message); }
      await load({ force: true });
    }

    function placement(s) {
      const sel = el("select", { "aria-label": "move session " + s.id.slice(0, 8), onchange: (e) => { e.target.blur(); move(s, e.target.value); } },
        el("option", { value: "", selected: !s.movedTo }, s.movedTo ? "Clear move" : `Auto (${labels.get(s.accountId) || s.accountId || "-"})`),
        accounts.map((a) => el("option", { value: a.id, selected: a.id === s.movedTo }, "Move to " + a.label + ` (p${a.priority})`)));
      return el("span", { class: "inline", onclick: (e) => e.stopPropagation() }, sel,
        errors.has(s.id) ? el("span", { class: "field-error" }, errors.get(s.id)) : null);
    }

    function sessionDetail(s) {
      const facts = [
        ["session", s.id], ["folder", s.cwd], ["git root", s.gitRoot], ["remote", s.remote],
        ["branch", s.branch], ["machine", (s.deviceId || "").slice(0, 12)], ["client", s.clientVersion],
        ["models", (s.models || []).join(", ")], ["seen", `${clock(s.firstSeen)} → ${clock(s.lastSeen)}`],
        ["tokens", `${s.requests} req · in ${formatTokens(s.inputTokens)} · out ${formatTokens(s.outputTokens)} · cache r ${formatTokens(s.cacheReadTokens)} w ${formatTokens(s.cacheWriteTokens)}`],
      ];
      const accts = [...(s.accounts || [])].sort((a, b) => a.firstAt - b.firstAt);
      return el("div", { class: "session-detail" },
        el("dl", { class: "facts" }, facts.flatMap(([k, v]) => [el("dt", {}, k), el("dd", {}, v || "-")])),
        el("table", { class: "feed" },
          el("thead", {}, el("tr", {}, ["account", "requests", "cost", "first", "last"].map((h) => el("th", {}, h)))),
          el("tbody", {}, accts.map((a) => el("tr", {},
            el("td", {}, labels.get(a.accountId) || a.accountId), el("td", { class: "num" }, a.requests),
            el("td", { class: "num" }, formatCostMicros(a.costMicros)), el("td", {}, clock(a.firstAt)), el("td", {}, clock(a.lastAt)))))));
    }

    function sessionRow(s) {
      const d = el("details", { class: "session", open: open.has("s:" + s.id) },
        el("summary", {},
          el("code", { class: "muted" }, s.id.slice(0, 8)),
          el("span", { class: "branch" }, s.branch || "-"),
          el("span", { class: "folder muted", title: s.cwd || "" }, tailPath(s.cwd)),
          el("span", { class: "acct" }, labels.get(s.movedTo || s.accountId) || s.movedTo || s.accountId || "-",
            s.movedTo ? el("span", { class: "pill warn", title: "moved by you" }, "moved") : null),
          el("span", { class: "muted num" }, ago(s.lastSeen)),
          el("span", { class: "num" }, formatCostMicros(s.costMicros)),
          placement(s)),
        sessionDetail(s));
      d.addEventListener("toggle", () => { d.open ? open.add("s:" + s.id) : open.delete("s:" + s.id); expandAll.textContent = allOpen() ? "Collapse all" : "Expand all"; });
      return d;
    }

    function draw() {
      const groups = groupSessions(sessions, projects);
      summary.textContent = `${sessions.length} live session${sessions.length === 1 ? "" : "s"} in the last 24h · project spend over ${win}`;
      expandAll.textContent = allOpen() ? "Collapse all" : "Expand all";
      if (!sessions.length) {
        list.replaceChildren(el("div", { class: "empty-state muted" }, "No sessions in the last 24h."));
        return;
      }
      list.replaceChildren(...groups.map((g) => {
        const d = el("details", { class: "project", open: !closedProjects.has(g.key) },
          el("summary", {},
            el("strong", {}, g.key ? g.name : "unattributed"),
            el("span", { class: "muted" }, `${g.sessions.length} live`),
            el("span", { class: "num" }, formatCostMicros(g.spend), el("span", { class: "muted" }, " / " + win))),
          g.sessions.map(sessionRow));
        d.addEventListener("toggle", () => { d.open ? closedProjects.delete(g.key) : closedProjects.add(g.key); expandAll.textContent = allOpen() ? "Collapse all" : "Expand all"; });
        return d;
      }));
    }

    async function load({ force = false } = {}) {
      const to = Date.now(), from = to - WINDOWS[win];
      try {
        [sessions, projects, accounts] = await Promise.all([
          api("/sessions"), api(`/projects?from=${from}&to=${to}`), api("/accounts"),
        ]);
        labels = new Map(accounts.map((a) => [a.id, a.label]));
      } catch (e) {
        summary.replaceChildren(el("span", { class: "error-text" }, e.message));
        return;
      }
      // Never redraw under an open dropdown: the operator is mid-choice.
      if (!force && list.contains(document.activeElement) && document.activeElement.tagName === "SELECT") return;
      draw();
    }

    // Not faster: a 30-day project rollup reads every request in the window.
    this.stop = startPolling(() => load(), 10000);
  },
  unmount() { this.stop?.(); },
});
