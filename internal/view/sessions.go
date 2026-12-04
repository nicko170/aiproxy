package view

import (
	"context"
	"fmt"
	"time"

	"github.com/nicko170/aiproxy/internal/metrics"
)

// liveSessionWindow is how far back a session's last request may be for it to
// count as live.
const liveSessionWindow = 24 * time.Hour

func (l *Local) Sessions(ctx context.Context) ([]Session, error) {
	since := time.Now().Add(-liveSessionWindow).UnixMilli()
	rows, err := l.metrics.ActiveSessions(ctx, since)
	if err != nil {
		return nil, err
	}
	out := make([]Session, 0, len(rows))
	for _, r := range rows {
		s := Session{
			ID: r.SessionID, Project: r.Project, ProjectName: r.ProjectName,
			Cwd: r.Cwd, GitRoot: r.GitRoot, Branch: r.Branch, Remote: r.Remote,
			DeviceID: r.DeviceID, ClientVersion: r.ClientVersion,
			FirstSeen: r.FirstSeen, LastSeen: r.LastSeen, Requests: r.Requests,
			InputTokens: r.InputTokens, OutputTokens: r.OutputTokens,
			CacheReadTokens: r.CacheReadTokens, CacheWriteTokens: r.CacheWriteTokens,
			CostMicros: r.CostMicros, Models: r.Models,
		}
		if s.Models == nil {
			s.Models = []string{}
		}
		s.Accounts = make([]SessionAccount, 0, len(r.Accounts))
		var lastAcct string
		var lastAt int64
		for _, a := range r.Accounts {
			// A request no account could take is recorded with an empty
			// account; it is not a placement, so it is not listed as one.
			if a.AccountID == "" {
				continue
			}
			s.Accounts = append(s.Accounts, SessionAccount{
				AccountID: a.AccountID, Requests: a.Requests, CostMicros: a.CostMicros,
				FirstAt: a.FirstAt, LastAt: a.LastAt,
			})
			if a.LastAt >= lastAt {
				lastAcct, lastAt = a.AccountID, a.LastAt
			}
		}
		s.AccountID, s.MovedTo = l.mgr.SessionPlacement(r.SessionID)
		if s.AccountID == "" {
			s.AccountID = lastAcct
		}
		out = append(out, s)
	}
	return out, nil
}

func (l *Local) ProjectSpend(ctx context.Context, w Window) ([]ProjectSpend, error) {
	rows, err := l.metrics.ProjectSpend(ctx, metrics.Window{From: w.From, To: w.To})
	if err != nil {
		return nil, err
	}
	out := make([]ProjectSpend, 0, len(rows))
	for _, p := range rows {
		out = append(out, ProjectSpend{
			Project: p.Project, ProjectName: p.ProjectName, Sessions: p.Sessions,
			Requests: p.Requests, InputTokens: p.InputTokens, OutputTokens: p.OutputTokens,
			CacheReadTokens: p.CacheReadTokens, CacheWriteTokens: p.CacheWriteTokens,
			CostMicros: p.CostMicros,
		})
	}
	return out, nil
}

// MoveSession is live-only, like PinAccount: a move that survived a restart
// would keep steering a session long after the operator forgot setting it.
func (l *Local) MoveSession(_ context.Context, sessionID, accountID string) error {
	if accountID != "" {
		if _, ok := l.mgr.Get(accountID); !ok {
			return fmt.Errorf("%w: %q", ErrUnknownAccount, accountID)
		}
	}
	return l.mgr.MoveSession(sessionID, accountID)
}
