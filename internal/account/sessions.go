package account

import (
	"errors"
	"fmt"
	"time"
)

// ErrMoveRefused reports a move to an account that could not serve the session:
// disabled, errored, or out of account-wide quota. The next request would end
// such a move at once, so it is refused while the operator is looking.
var ErrMoveRefused = errors.New("cannot move session there")

const (
	// sessionIdle is how long a session may go without a request before its
	// affinity, route and move are forgotten.
	sessionIdle = 24 * time.Hour
	// sessionPruneEvery bounds how often the prune sweep runs.
	sessionPruneEvery = 10 * time.Minute
)

// MoveSession sends one session to accountID ahead of the pin, affinity and
// ranking, until that account runs out or the session goes idle. An empty
// accountID clears the move.
//
// A move must beat priority: affinity yields to a better priority, so without
// this an operator moving a session onto a fallback account would watch it
// bounce straight back.
func (m *Manager) MoveSession(sessionID, accountID string) error {
	if sessionID == "" {
		return fmt.Errorf("empty session id")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if accountID == "" {
		delete(m.moves, sessionID)
		return nil
	}
	a := m.byID[accountID]
	if a == nil {
		return fmt.Errorf("unknown account %q", accountID)
	}
	switch {
	case a.Disabled:
		return fmt.Errorf("%w: %s is disabled", ErrMoveRefused, a.Label)
	case a.Status == StatusErrored:
		return fmt.Errorf("%w: %s needs attention (%s)", ErrMoveRefused, a.Label, a.LastError)
	case m.pinExhaustedLocked(a, m.opts.Now().UnixMilli()):
		return fmt.Errorf("%w: %s is out of quota", ErrMoveRefused, a.Label)
	}
	m.moves[sessionID] = accountID
	m.touchSessionLocked(sessionID)
	return nil
}

// SessionPlacement reports where a session is: current is the account that
// last served it (affinity), moved the account it has been moved to, if any.
func (m *Manager) SessionPlacement(sessionID string) (current, moved string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.affinity[sessionID], m.moves[sessionID]
}

// TouchSession records activity for a session and prunes idle ones.
func (m *Manager) TouchSession(sessionID string) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.touchSessionLocked(sessionID)
}

func (m *Manager) touchSessionLocked(sessionID string) {
	now := m.opts.Now().UnixMilli()
	m.sessionSeen[sessionID] = now
	if now-m.lastSessionPrune < sessionPruneEvery.Milliseconds() {
		return
	}
	m.lastSessionPrune = now
	cutoff := now - sessionIdle.Milliseconds()
	for id, seen := range m.sessionSeen {
		if seen <= cutoff {
			delete(m.sessionSeen, id)
			delete(m.affinity, id)
			delete(m.sessionRoutes, id)
			delete(m.moves, id)
		}
	}
}

// movedChoiceLocked resolves a session's move for one request, with the same
// rules as the global pin (see pinnedChoiceLocked): ineligible keeps the move,
// exhausted ends it.
func (m *Manager) movedChoiceLocked(req SelectRequest, nowMS int64) *Account {
	if req.SessionID == "" {
		return nil
	}
	id, ok := m.moves[req.SessionID]
	if !ok {
		return nil
	}
	a := m.byID[id]
	if a == nil {
		delete(m.moves, req.SessionID)
		return nil
	}
	if req.Strict && a.Group != req.Group {
		return nil
	}
	if m.eligibleLocked(a, req, nowMS) {
		return a
	}
	if m.pinExhaustedLocked(a, nowMS) {
		delete(m.moves, req.SessionID)
	}
	return nil
}
