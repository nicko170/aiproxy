# Sessions: see every live session, move it, and attribute spend to projects

**Status:** approved (approach A), building
**Date:** 2026-12-04
**Lands in:** v0.7.0, together with the affinity-yields-to-priority fix (a44b7dc).

## 1. Intent

aiproxy routes Claude Code sessions across many accounts, but the operator
cannot see them. A session is an opaque id in an in-memory map. You cannot tell
which sessions are live, what they are working on, which account each sits on,
or what a project has cost. When a session ends up on the wrong account (the
incident that prompted this: sessions sat on a weekly-only fallback for 32h),
the only lever is a global pin.

This adds:

- a **live session list**: every session seen in the last 24h, where it is
  (account), what it is (project, folder, branch, machine, client), and what it
  has cost;
- the ability to **move one session** to another account, live;
- **spend by project and folder**, informational only (no billing or export),
  **backfilled**: once a session reveals its project, all of that session's
  retained history counts toward the project.

## 2. Goals, non-goals, anti-goals

**Goals**

- A Sessions screen in the **TUI** and the **web dashboard**, grouped by project,
  expandable per project and per session, with an expand-all toggle.
- Sessions drop off the live list after **24h idle**. Their spend stays in the
  project rollups for the metrics retention window.
- Move a session to any account, or clear the move, from either UI or the
  control API. Live, no restart.
- Project spend over a selectable window (24h / 7d / 30d).

**Non-goals**

- Billing accuracy, CSV export, per-month invoicing.
- Attributing requests whose session never sends a body we can read. They show
  as "unattributed".
- Persisting moves across restarts. A move lives as long as the session's other
  in-memory state does.
- Storing request bodies or prompts. Only the handful of fields in §4.1.

**Anti-goals**

- **Adding latency to the request path.** Extraction must be cheap, rate-limited
  per session, and writes go through the existing non-blocking ingester.
- **A move that does not stick.** Since affinity now yields to priority
  (a44b7dc), moving a session onto a fallback account would bounce straight
  back. A move is an operator decision and must beat priority, group
  preference and the global pin.
- **Unbounded memory.** The session maps (affinity, routes, moves) are never
  pruned today. They must be after 24h idle.

## 3. Approaches considered

- **A. A sessions table in metrics.db, with spend joined at query time (chosen).**
  Session metadata is written once per session (refreshed at most every minute)
  through the ingester. Spend comes from joining `requests.session_id` to
  `sessions`, so learning a session's project late attributes all of its past
  requests. That is the backfill.
- **B. Live sessions in memory only.** Simplest, but loses project data on
  restart and cannot backfill. Fails the spend goal.
- **C. Denormalise project onto each request row.** Faster rollups, but backfill
  means rewriting old rows in a ~430 MB table, and the rollup tables would need
  a new dimension. More work for the same result.

## 4. Design

### 4.1 What Claude Code sends (verified against claude-cli 2.1.336)

| Source | Field | Use |
|---|---|---|
| header `X-Claude-Code-Session-Id` | session id | key (already used) |
| header `User-Agent` | `claude-cli/2.1.336 (external, cli)` | client version |
| body `safeguards[].classifier_context.live_cwd` | cwd | folder |
| body `…classifier_context.git_state.root` | git root | project fallback |
| body `…classifier_context.git_state.branch` | branch | display |
| body `…git_state.visibility.origin.{host,remote}` | `github.com`, `owner/repo` | project key |
| body `metadata.user_id` (JSON string) `.device_id` | device id | machine |
| system prompt `Primary working directory: <path>` | cwd | fallback when `safeguards` is absent |

`safeguards` is undocumented and may change, so every field is optional and
the system-prompt line is the fallback for cwd. Parsing never fails a request.

**Project key**: `host/owner/repo` when a remote is known, else the git root
path, else the cwd. **Project name**: `owner/repo`, else the base name of the
root/cwd. Worktrees and other machines on the same repo therefore roll up
together; the folder still shows per session.

### 4.2 Capture

In the proxy handler, after the body is read and the session id is known, a
small `sessionTracker` (proxy package) decides whether to extract: when the
session is new to it or was last extracted more than 60s ago. Extraction decodes
only the top-level object into `json.RawMessage` fields and reads the few keys
above. The resulting `metrics.SessionInfo` is queued with a new non-blocking
`Ingester.RecordSession`. The tracker forgets sessions idle for 24h.

### 4.3 Storage (metrics schema v2)

```sql
CREATE TABLE sessions (
  session_id     TEXT PRIMARY KEY,
  first_seen     INTEGER NOT NULL,
  last_seen      INTEGER NOT NULL,
  project        TEXT,   -- key per 4.1
  project_name   TEXT,
  cwd            TEXT,
  git_root       TEXT,
  branch         TEXT,
  remote         TEXT,   -- host/owner/repo
  device_id      TEXT,
  client_version TEXT
);
CREATE INDEX requests_session_started ON requests(session_id, started_at);
```

Upsert: `first_seen = min`, `last_seen = max`, each metadata column takes the
new value when non-empty and keeps the old one otherwise. Retention deletes
sessions whose `last_seen` is past the cutoff, in the same pass as requests.

The index build runs once at migration time on the existing table. On the
current ~430 MB database that is seconds, and it happens before the listener
opens.

### 4.4 Moving a session (account.Manager)

The Manager's per-session state (affinity, route, and the new **move**) gets a
last-seen time, and entries idle for 24h are pruned (checked at most every few
minutes, from the request path, under the existing lock).

`MoveSession(sessionID, accountID)` records a move; an empty account id clears
it. A move to an account that is disabled, errored or out of account-wide quota
is refused (`ErrMoveRefused`, HTTP 409): the next request would end it at once.
A session's project key only ever upgrades (folder → git root → remote), so a
request carrying less context cannot move the session's history to another
project. In `Select`, the move is checked **first**, ahead of the global pin, because
it is the more specific operator decision:

- eligible: serve it (beats group preference, priority and the global pin);
- strict request whose group the moved-to account is not in: skip it, keep it
  (same rule as the global pin);
- ineligible but recoverable (rate-limited, excluded, lacks the model): fall
  through, keep the move;
- exhausted (per `pinExhaustedLocked`): clear the move, fall through.

Removing an account drops moves that point at it, the same way it drops
affinity today. `Sessions()` reports each live session's current account
(affinity) and its move, if any.

### 4.5 View API and control routes

New `view.Source` methods, each with one control route (enforced by
`TestEveryViewSourceMethodHasAControlRoute`):

- `Sessions(ctx) ([]Session, error)` → `GET /api/v1/sessions`. Sessions with
  activity in the last 24h, newest first. Each session has its metadata, current
  account, move target, first/last seen, lifetime totals (requests, tokens,
  cost), models used, and a per-account breakdown (requests, cost, first, last).
- `ProjectSpend(ctx, Window) ([]ProjectSpend, error)` → `GET /api/v1/projects`.
  Per project over the window: name, key, session count, requests, tokens,
  cost. Sessions with no known project roll into one `""` row ("unattributed").
- `MoveSession(ctx, sessionID, accountID) error` →
  `POST /api/v1/sessions/{id}/account` with `{"accountId": "..."}`; empty
  clears.

### 4.6 TUI

A sixth screen, **Sessions** (key `6`, last in tab order, so the existing
`1`–`5` keys keep their screens). It shows a tree grouped by project:

```
 window: 24h (w)                                     e: expand all  m: move  x: clear move
▾ nicko170/aiproxy        3 live   $41.20 / 24h
    ▸ 7ee3b5f4  main      ~/code/aiproxy        hello      2m ago    $18.10
    ▸ 0afc8fb2  fix/x     ~/code/aiproxy-wt2    P1 pers ⇢  1h ago    $23.10
▸ greenthread/gt          2 live   $96.00 / 24h
▸ unattributed            5 live   $310.00 / 24h
```

- Up/down moves the cursor. Enter/space toggles the row. `e` expands or
  collapses everything.
- An expanded session shows its folder, git root, branch, machine (short device
  id), client version, models, first/last seen, token totals and per-account
  history.
- `m` on a session opens an account picker; `x` clears its move. A moved
  session shows `⇢` next to its account.
- `w` cycles the project-spend window 24h → 7d → 30d.
- Projects are sorted by spend in the window; sessions by last seen.

### 4.7 Web dashboard

A **Sessions** screen with the same tree: collapsible project groups, expandable
session rows, an expand-all control, a window selector, and a per-session
account dropdown that moves the session (with a "clear move" option).

## 5. Left to the builder

- Exact column widths and colours, following the existing theme helpers.
- Where the tracker lives in the handler, as long as it runs after the body
  read and before the request is attempted.
- Both screens poll every 10s while visible (a 30-day rollup reads every request
  in the window, so not faster).
