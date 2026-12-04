package account

import (
	"errors"
	"testing"
	"time"

	"github.com/nicko170/aiproxy/internal/config"
	"github.com/nicko170/aiproxy/internal/provider"
)

func TestSelectMovedSessionBeatsPriorityPinAndAffinity(t *testing.T) {
	m := mgr(t, acct("p0", 0), acct("p1", 1), acct("other", 0))
	m.RecordSession("s", "other")
	if err := m.Pin("other"); err != nil {
		t.Fatal(err)
	}
	if err := m.MoveSession("s", "p1"); err != nil {
		t.Fatal(err)
	}
	if got := mustSelect(t, m, SelectRequest{SessionID: "s"}); got != "p1" {
		t.Errorf("moved session went to %q, want p1 despite priority, pin and affinity", got)
	}
	if got := mustSelect(t, m, SelectRequest{SessionID: "unmoved"}); got != "other" {
		t.Errorf("an unmoved session went to %q, want the global pin", got)
	}
	if cur, moved := m.SessionPlacement("s"); cur != "other" || moved != "p1" {
		t.Errorf("SessionPlacement = %q, %q", cur, moved)
	}

	if err := m.MoveSession("s", ""); err != nil {
		t.Fatal(err)
	}
	if _, moved := m.SessionPlacement("s"); moved != "" {
		t.Errorf("move not cleared: %q", moved)
	}
	if err := m.MoveSession("s", "ghost"); err == nil {
		t.Error("moving to an unknown account must fail")
	}
}

func TestSelectMoveKeptWhileRateLimitedClearedWhenExhausted(t *testing.T) {
	m := mgr(t, acct("p0", 0), acct("p1", 1))
	if err := m.MoveSession("s", "p1"); err != nil {
		t.Fatal(err)
	}

	m.MarkRateLimited("p1", time.Hour)
	if got := mustSelect(t, m, SelectRequest{SessionID: "s"}); got != "p0" {
		t.Errorf("selected %q, want p0 while p1 is rate limited", got)
	}
	if _, moved := m.SessionPlacement("s"); moved != "p1" {
		t.Errorf("a transient hold must keep the move, got %q", moved)
	}
	m.ClearRateLimited("p1")
	if got := mustSelect(t, m, SelectRequest{SessionID: "s"}); got != "p1" {
		t.Errorf("selected %q, want p1 back once its hold clears", got)
	}

	m.UpdateQuota("p1", []provider.QuotaBucket{{Name: "7d", Utilization: 1}})
	if got := mustSelect(t, m, SelectRequest{SessionID: "s"}); got != "p0" {
		t.Errorf("selected %q, want p0 once p1 is exhausted", got)
	}
	if _, moved := m.SessionPlacement("s"); moved != "" {
		t.Errorf("an exhausted target must end the move, got %q", moved)
	}
}

func TestSelectStrictSkipsMoveOutsideGroup(t *testing.T) {
	m := mgr(t, grouped("a", 0, ""), grouped("g", 0, "gt"))
	if err := m.MoveSession("s", "a"); err != nil {
		t.Fatal(err)
	}
	if got := mustSelect(t, m, SelectRequest{SessionID: "s", Group: "gt", Strict: true}); got != "g" {
		t.Errorf("strict gt work went to %q, want g: a strict rule is a wall", got)
	}
	if got := mustSelect(t, m, SelectRequest{SessionID: "s", Group: "gt"}); got != "a" {
		t.Errorf("non-strict work went to %q, want the moved-to a", got)
	}
}

func TestRemoveDropsMovesToThatAccount(t *testing.T) {
	m := mgr(t, acct("a", 0), acct("b", 1))
	if err := m.MoveSession("s", "b"); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove("b"); err != nil {
		t.Fatal(err)
	}
	if _, moved := m.SessionPlacement("s"); moved != "" {
		t.Errorf("move to a removed account survived: %q", moved)
	}
	if got := mustSelect(t, m, SelectRequest{SessionID: "s"}); got != "a" {
		t.Errorf("selected %q, want a", got)
	}
}

func TestTouchSessionPrunesIdleSessions(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	m := New([]config.Account{acct("a", 0), acct("b", 0)},
		map[string]provider.Provider{"stub": &stubProvider{}},
		Options{SessionAffinity: true, Now: func() time.Time { return now }})

	m.TouchSession("old")
	m.RecordSession("old", "b")
	if err := m.MoveSession("old", "b"); err != nil {
		t.Fatal(err)
	}
	m.Classify("old", nil)

	now = now.Add(23 * time.Hour)
	m.TouchSession("live")
	if cur, _ := m.SessionPlacement("old"); cur != "b" {
		t.Fatalf("pruned before 24h idle: current = %q", cur)
	}

	now = now.Add(2 * time.Hour) // old idle 25h, live idle 2h
	m.TouchSession("live")
	if cur, moved := m.SessionPlacement("old"); cur != "" || moved != "" {
		t.Errorf("idle session kept: current=%q moved=%q", cur, moved)
	}
	m.mu.Lock()
	_, seen := m.sessionSeen["live"]
	m.mu.Unlock()
	if !seen {
		t.Error("an active session was pruned")
	}
}

// A move the next request would immediately end is refused up front, so the
// operator sees why instead of watching it vanish.
func TestMoveSessionRefusesAnAccountThatCannotServe(t *testing.T) {
	m := mgr(t, acct("ok", 0), acct("off", 0), acct("spent", 0))
	m.byID["off"].Disabled = true
	m.UpdateQuota("spent", []provider.QuotaBucket{{Name: "7d", Utilization: 1}})
	for _, id := range []string{"off", "spent"} {
		if err := m.MoveSession("s", id); !errors.Is(err, ErrMoveRefused) {
			t.Errorf("move to %s: err = %v, want ErrMoveRefused", id, err)
		}
	}
	if err := m.MoveSession("s", "ok"); err != nil {
		t.Errorf("move to a healthy account: %v", err)
	}
}
