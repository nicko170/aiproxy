package tui

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/nicko170/aiproxy/internal/view"
)

// moveRecordingSource records MoveSession calls, over an embedded nil
// view.Source: nothing else on the seam is touched.
type moveRecordingSource struct {
	view.Source
	moves [][2]string
}

func (s *moveRecordingSource) MoveSession(_ context.Context, id, acct string) error {
	s.moves = append(s.moves, [2]string{id, acct})
	return nil
}

func sessionsModel() Model {
	m := fixtureModel(120, 28)
	m.screen = screenSessions
	m.sess.list, m.sess.projects = fixtureSessions()
	return m
}

func pressKeys(t *testing.T, m Model, keys ...string) (Model, tea.Cmd) {
	t.Helper()
	var cmd tea.Cmd
	for _, k := range keys {
		var next tea.Model
		next, cmd = m.handleKey(keyFor(k))
		m = next.(Model)
	}
	return m, cmd
}

func TestSessionsGroupsByProjectUnattributedLast(t *testing.T) {
	m := sessionsModel()
	g := m.sessionGroups()
	if len(g) != 2 || g[0].key != "github.com/acme/proxy" || g[1].key != "" {
		t.Fatalf("groups = %+v, want acme/proxy then unattributed despite its higher spend", g)
	}
	if len(g[0].sessions) != 2 || g[0].spend != 41_200_000 {
		t.Errorf("acme group = %+v", g[0])
	}
	frame := m.View()
	for _, want := range []string{"acme/proxy", "unattributed", "2 live", "$41.20 / 24h", "7ee3b5f4", "⇢"} {
		if !strings.Contains(frame, want) {
			t.Errorf("frame lacks %q:\n%s", want, frame)
		}
	}
}

func TestSessionsExpandAllTogglesEverything(t *testing.T) {
	m := sessionsModel()
	m, _ = pressKeys(t, m, "e")
	for _, s := range m.sess.list {
		if !m.sess.expanded[s.ID] {
			t.Errorf("session %s not expanded after e", s.ID)
		}
	}
	if !strings.Contains(m.View(), "ec39f212411f") {
		t.Error("expanded frame lacks the machine id")
	}
	m, _ = pressKeys(t, m, "e")
	if len(m.sess.expanded) != 0 {
		t.Errorf("expanded = %v after a second e", m.sess.expanded)
	}
	if rows := m.sessionRows(); len(rows) != 2 {
		t.Errorf("rows = %d after collapsing all, want just the 2 project headers", len(rows))
	}
}

func TestSessionsEnterTogglesProjectAndSession(t *testing.T) {
	m := sessionsModel()
	m, _ = pressKeys(t, m, "enter") // cursor on the first project header
	if !m.sess.collapsed["github.com/acme/proxy"] {
		t.Fatal("enter on a project header must collapse it")
	}
	m, _ = pressKeys(t, m, "enter", "down", "enter")
	if !m.sess.expanded["7ee3b5f4-b2de-4fd5-9c28-d7ae59493a7a"] {
		t.Error("enter on a session must expand it")
	}
}

func TestSessionsMovePickerMovesTheSelectedSession(t *testing.T) {
	m := sessionsModel()
	rec := &moveRecordingSource{}
	m.src = rec
	m, _ = pressKeys(t, m, "down", "m")
	if !m.sess.picking {
		t.Fatal("m must open the picker on a session row")
	}
	if m.sess.pickSel != 0 {
		t.Errorf("picker starts on %d, want the session's current account (a1, index 0)", m.sess.pickSel)
	}
	// Global keys must not leak through the open picker.
	m, _ = pressKeys(t, m, "4")
	if m.screen != screenSessions || !m.sess.picking {
		t.Fatal("a global key escaped the modal picker")
	}
	m, cmd := pressKeys(t, m, "down", "enter")
	if m.sess.picking {
		t.Error("picker still open after enter")
	}
	if cmd == nil {
		t.Fatal("enter produced no command")
	}
	if msg, ok := cmd().(actionMsg); !ok || msg.err != nil {
		t.Fatalf("command result = %#v", msg)
	}
	if len(rec.moves) != 1 || rec.moves[0] != [2]string{"7ee3b5f4-b2de-4fd5-9c28-d7ae59493a7a", "a2"} {
		t.Errorf("moves = %v, want the session moved to a2", rec.moves)
	}
}

func TestSessionsClearMoveOnlyWhenMoved(t *testing.T) {
	m := sessionsModel()
	rec := &moveRecordingSource{}
	m.src = rec
	if _, cmd := pressKeys(t, m, "down", "x"); cmd != nil {
		t.Error("x on an unmoved session should do nothing")
	}
	_, cmd := pressKeys(t, m, "down", "down", "x")
	if cmd == nil {
		t.Fatal("x on a moved session produced no command")
	}
	cmd()
	if len(rec.moves) != 1 || rec.moves[0] != [2]string{"0afc8fb2-1111-2222-3333-444455556666", ""} {
		t.Errorf("moves = %v, want a clear for 0afc8fb2", rec.moves)
	}
}

func TestSessionsWindowCycles(t *testing.T) {
	m := sessionsModel()
	m, cmd := pressKeys(t, m, "w")
	if sessionWindows[m.sess.window].label != "7d" || cmd == nil {
		t.Errorf("window = %s, cmd = %v: w must move to 7d and refetch", sessionWindows[m.sess.window].label, cmd)
	}
	if !strings.Contains(m.View(), "over 7d") {
		t.Error("frame does not show the new window")
	}
}

// reordered returns the fixture with the second session now most recent, so a
// refresh puts it first within its project.
func reordered(m Model) sessionsMsg {
	list, projects := fixtureSessions()
	list[0], list[1] = list[1], list[0]
	return sessionsMsg{list: list, projects: projects, window: m.sess.window}
}

func TestSessionsPickerMovesTheSessionItWasOpenedFor(t *testing.T) {
	m := sessionsModel()
	rec := &moveRecordingSource{}
	m.src = rec
	m, _ = pressKeys(t, m, "down", "m") // picker on 7ee3b5f4
	next, _ := m.Update(reordered(m))   // a poll lands while the picker is open
	m = next.(Model)
	_, cmd := pressKeys(t, m, "down", "enter")
	if cmd == nil {
		t.Fatal("no command")
	}
	cmd()
	if len(rec.moves) != 1 || rec.moves[0][0] != "7ee3b5f4-b2de-4fd5-9c28-d7ae59493a7a" {
		t.Errorf("moves = %v, want the session the picker was opened for", rec.moves)
	}
}

func TestSessionsCursorFollowsTheSessionAcrossRefresh(t *testing.T) {
	m := sessionsModel()
	m, _ = pressKeys(t, m, "down") // on 7ee3b5f4
	next, _ := m.Update(reordered(m))
	m = next.(Model)
	if s, ok := m.selectedSession(); !ok || s.ID != "7ee3b5f4-b2de-4fd5-9c28-d7ae59493a7a" {
		t.Errorf("selected %q after refresh, want the cursor to stay on 7ee3b5f4", s.ID)
	}
}

func TestSessionsIgnoresAResponseForAnotherWindow(t *testing.T) {
	m := sessionsModel()
	m, _ = pressKeys(t, m, "w") // now 7d
	stale := sessionsMsg{list: nil, projects: nil, window: 0}
	next, _ := m.Update(stale)
	m = next.(Model)
	if len(m.sess.list) == 0 {
		t.Error("a late 24h response replaced the data shown under 7d")
	}
}
