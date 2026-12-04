package metrics

import (
	"cmp"
	"context"
	"fmt"
	"slices"
)

// SessionAccountRow is one account's share of a session.
type SessionAccountRow struct {
	AccountID  string
	Requests   int64
	CostMicros int64
	FirstAt    int64
	LastAt     int64
}

// SessionRow is a session's context and its lifetime totals over the retained
// history. FirstSeen and LastSeen come from its requests, not from the sessions
// table, so a session whose context was never captured is still listed.
type SessionRow struct {
	SessionInfo
	FirstSeen        int64
	LastSeen         int64
	Requests         int64
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	CostMicros       int64
	Models           []string
	Accounts         []SessionAccountRow
}

// ProjectRow is one project's spend over a window. Project "" collects every
// session whose context is not (yet) known.
type ProjectRow struct {
	Project          string
	ProjectName      string
	Sessions         int64
	Requests         int64
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	CostMicros       int64
}

// ActiveSessions lists sessions with at least one request at or after since,
// most recently active first.
func (s *Store) ActiveSessions(ctx context.Context, since int64) ([]SessionRow, error) {
	rows, err := s.db.QueryContext(ctx, `
WITH live AS (
  -- Pinned to the time index: left alone, the planner prefers a full covering
  -- scan of requests_session_started for the DISTINCT, which reads every row.
  SELECT DISTINCT session_id FROM requests INDEXED BY requests_started
  WHERE started_at >= ? AND session_id IS NOT NULL AND session_id != ''
)
SELECT r.session_id, r.account_id, COALESCE(r.model, ''),
       count(*), min(r.started_at), max(r.started_at),
       COALESCE(sum(r.input_tokens),0), COALESCE(sum(r.output_tokens),0),
       COALESCE(sum(r.cache_read_tokens),0), COALESCE(sum(r.cache_write_tokens),0),
       COALESCE(sum(r.cost_micros),0)
FROM requests r JOIN live l ON l.session_id = r.session_id
GROUP BY r.session_id, r.account_id, r.model`, since)
	if err != nil {
		return nil, fmt.Errorf("active sessions: %w", err)
	}
	defer rows.Close()

	byID := map[string]*SessionRow{}
	acctIdx := map[string]map[string]int{} // session -> account -> index into Accounts
	var order []string
	for rows.Next() {
		var id, acct, model string
		var n, first, last, in, out, cr, cw, c int64
		if err := rows.Scan(&id, &acct, &model, &n, &first, &last, &in, &out, &cr, &cw, &c); err != nil {
			return nil, fmt.Errorf("scan active session: %w", err)
		}
		r := byID[id]
		if r == nil {
			r = &SessionRow{SessionInfo: SessionInfo{SessionID: id}, FirstSeen: first, LastSeen: last}
			byID[id] = r
			acctIdx[id] = map[string]int{}
			order = append(order, id)
		}
		r.FirstSeen = min(r.FirstSeen, first)
		r.LastSeen = max(r.LastSeen, last)
		r.Requests += n
		r.InputTokens += in
		r.OutputTokens += out
		r.CacheReadTokens += cr
		r.CacheWriteTokens += cw
		r.CostMicros += c
		if model != "" && !slices.Contains(r.Models, model) {
			r.Models = append(r.Models, model)
		}
		i, ok := acctIdx[id][acct]
		if !ok {
			i = len(r.Accounts)
			acctIdx[id][acct] = i
			r.Accounts = append(r.Accounts, SessionAccountRow{AccountID: acct, FirstAt: first, LastAt: last})
		}
		a := &r.Accounts[i]
		a.Requests += n
		a.CostMicros += c
		a.FirstAt = min(a.FirstAt, first)
		a.LastAt = max(a.LastAt, last)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("active sessions: %w", err)
	}
	if len(order) == 0 {
		return nil, nil
	}

	if err := s.fillSessionInfo(ctx, since, byID); err != nil {
		return nil, err
	}

	out := make([]SessionRow, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	sortSessions(out)
	return out, nil
}

// fillSessionInfo copies each known session's context onto its row.
func (s *Store) fillSessionInfo(ctx context.Context, since int64, byID map[string]*SessionRow) error {
	rows, err := s.db.QueryContext(ctx, `
SELECT session_id, COALESCE(project,''), COALESCE(project_name,''), COALESCE(cwd,''),
       COALESCE(git_root,''), COALESCE(branch,''), COALESCE(remote,''),
       COALESCE(device_id,''), COALESCE(client_version,'')
FROM sessions
WHERE session_id IN (SELECT DISTINCT session_id FROM requests INDEXED BY requests_started WHERE started_at >= ?)`, since)
	if err != nil {
		return fmt.Errorf("session info: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var si SessionInfo
		if err := rows.Scan(&si.SessionID, &si.Project, &si.ProjectName, &si.Cwd,
			&si.GitRoot, &si.Branch, &si.Remote, &si.DeviceID, &si.ClientVersion); err != nil {
			return fmt.Errorf("scan session info: %w", err)
		}
		if r := byID[si.SessionID]; r != nil {
			si.SeenAt = r.LastSeen
			r.SessionInfo = si
		}
	}
	return rows.Err()
}

// ProjectSpend totals requests in w by the project of their session. The join
// is what backfills: a session whose project is learned late counts toward it
// for every request it made, not only those after.
func (s *Store) ProjectSpend(ctx context.Context, w Window) ([]ProjectRow, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT COALESCE(x.project, ''), COALESCE(max(x.project_name), ''),
       count(DISTINCT r.session_id), count(*),
       COALESCE(sum(r.input_tokens),0), COALESCE(sum(r.output_tokens),0),
       COALESCE(sum(r.cache_read_tokens),0), COALESCE(sum(r.cache_write_tokens),0),
       COALESCE(sum(r.cost_micros),0)
FROM requests r LEFT JOIN sessions x ON x.session_id = r.session_id
WHERE r.started_at >= ? AND r.started_at < ?
  AND r.session_id IS NOT NULL AND r.session_id != ''
GROUP BY COALESCE(x.project, '')
ORDER BY 9 DESC, 1`, w.From, w.To)
	if err != nil {
		return nil, fmt.Errorf("project spend: %w", err)
	}
	defer rows.Close()
	var out []ProjectRow
	for rows.Next() {
		var p ProjectRow
		if err := rows.Scan(&p.Project, &p.ProjectName, &p.Sessions, &p.Requests,
			&p.InputTokens, &p.OutputTokens, &p.CacheReadTokens, &p.CacheWriteTokens, &p.CostMicros); err != nil {
			return nil, fmt.Errorf("scan project spend: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// sortSessions orders newest activity first; id breaks ties so the order is
// stable across reads.
func sortSessions(rs []SessionRow) {
	slices.SortFunc(rs, func(a, b SessionRow) int {
		if c := cmp.Compare(b.LastSeen, a.LastSeen); c != 0 {
			return c
		}
		return cmp.Compare(a.SessionID, b.SessionID)
	})
}
