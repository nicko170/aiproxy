package tui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/nicko170/aiproxy/internal/view"
)

// sessionsEvery is how often the Sessions screen re-reads while visible. Not
// faster: a 30-day project rollup reads every request in the window.
const sessionsEvery = 10 * time.Second

// sessionWindows are the project-spend windows w cycles through.
var sessionWindows = []struct {
	label string
	d     time.Duration
}{{"24h", 24 * time.Hour}, {"7d", 7 * 24 * time.Hour}, {"30d", 30 * 24 * time.Hour}}

type sessionsState struct {
	list     []view.Session
	projects []view.ProjectSpend
	err      string
	window   int

	// collapsed holds project keys whose sessions are hidden; expanded holds
	// session ids whose detail is shown. Projects start open, sessions closed.
	collapsed map[string]bool
	expanded  map[string]bool

	sel      int
	picking  bool   // account picker open
	pickFor  string // the session the picker was opened for
	pickSel  int
	fetching bool
	at       time.Time
}

type sessionsMsg struct {
	list     []view.Session
	projects []view.ProjectSpend
	err      error
	window   int // the window this was read for
}

// sessRow is one selectable line: a project header or a session.
type sessRow struct {
	project string // project key; "" is unattributed
	session int    // index into list, or -1 for a project header
}

// sessGroup is one project's live sessions, in display order.
type sessGroup struct {
	key, name string
	spend     int64 // over the selected window
	sessions  []int // indexes into list
}

func (m Model) fetchSessions() tea.Cmd {
	src := m.src
	parent := m.ctx
	win := m.sess.window
	d := sessionWindows[win].d
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, fetchTimeout)
		defer cancel()
		list, err := src.Sessions(ctx)
		if err != nil {
			return sessionsMsg{err: err, window: win}
		}
		now := time.Now()
		projects, err := src.ProjectSpend(ctx, view.Window{From: now.Add(-d).UnixMilli(), To: now.UnixMilli()})
		return sessionsMsg{list: list, projects: projects, err: err, window: win}
	}
}

// maybeFetchSessions starts a read when the screen is visible and the last one
// is stale.
func (m Model) maybeFetchSessions() (Model, tea.Cmd) {
	if m.screen != screenSessions || m.sess.fetching || m.now.Sub(m.sess.at) < sessionsEvery {
		return m, nil
	}
	m.sess.fetching = true
	return m, m.fetchSessions()
}

func (m Model) refetchSessions() (Model, tea.Cmd) {
	m.sess.fetching = true
	return m, m.fetchSessions()
}

func (m Model) updateSessions(msg tea.Msg) (Model, tea.Cmd) {
	r, ok := msg.(sessionsMsg)
	if !ok {
		return m, nil
	}
	m.sess.fetching = false
	if r.window != m.sess.window {
		return m, nil // read for a window the operator has since left
	}
	m.sess.at = m.now
	if r.err != nil {
		m.sess.err = r.err.Error()
		return m, nil
	}
	// The list re-sorts on every read, so the cursor follows what it was on
	// rather than staying at an index that now names something else.
	keep := m.selectedRowKey()
	m.sess.err = ""
	m.sess.list, m.sess.projects = r.list, r.projects
	rows := m.sessionRows()
	for i, row := range rows {
		if m.rowKey(row) == keep {
			m.sess.sel = i
			return m, nil
		}
	}
	if m.sess.sel >= len(rows) {
		m.sess.sel = max(0, len(rows)-1)
	}
	return m, nil
}

// sessionGroups groups live sessions by project, busiest project (by spend in
// the window) first, then most recently active.
func (m Model) sessionGroups() []sessGroup {
	spend := map[string]int64{}
	names := map[string]string{}
	for _, p := range m.sess.projects {
		spend[p.Project] = p.CostMicros
		names[p.Project] = p.ProjectName
	}
	idx := map[string]int{}
	var groups []sessGroup
	for i, s := range m.sess.list {
		g, ok := idx[s.Project]
		if !ok {
			g = len(groups)
			idx[s.Project] = g
			name := s.ProjectName
			if name == "" {
				name = names[s.Project]
			}
			groups = append(groups, sessGroup{key: s.Project, name: name, spend: spend[s.Project]})
		}
		groups[g].sessions = append(groups[g].sessions, i)
	}
	slices.SortStableFunc(groups, func(a, b sessGroup) int {
		if (a.key == "") != (b.key == "") {
			if a.key == "" {
				return 1 // unattributed last
			}
			return -1
		}
		return cmp.Compare(b.spend, a.spend)
	})
	return groups
}

func (m Model) sessionRows() []sessRow {
	var rows []sessRow
	for _, g := range m.sessionGroups() {
		rows = append(rows, sessRow{project: g.key, session: -1})
		if m.sess.collapsed[g.key] {
			continue
		}
		for _, i := range g.sessions {
			rows = append(rows, sessRow{project: g.key, session: i})
		}
	}
	return rows
}

// rowKey identifies a row across refreshes: "p:<project>" or "s:<session id>".
func (m Model) rowKey(r sessRow) string {
	if r.session < 0 {
		return "p:" + r.project
	}
	return "s:" + m.sess.list[r.session].ID
}

func (m Model) selectedRowKey() string {
	rows := m.sessionRows()
	if m.sess.sel < 0 || m.sess.sel >= len(rows) {
		return ""
	}
	return m.rowKey(rows[m.sess.sel])
}

// sessionByID finds a live session; ok is false once it has dropped off.
func (m Model) sessionByID(id string) (view.Session, bool) {
	for _, s := range m.sess.list {
		if s.ID == id {
			return s, true
		}
	}
	return view.Session{}, false
}

func (m Model) selectedSession() (view.Session, bool) {
	rows := m.sessionRows()
	if m.sess.sel < 0 || m.sess.sel >= len(rows) || rows[m.sess.sel].session < 0 {
		return view.Session{}, false
	}
	return m.sess.list[rows[m.sess.sel].session], true
}

func (m Model) sessionsKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	s := &m.sess
	key := msg.String()

	if s.picking {
		switch key {
		case "esc", "q":
			s.picking = false
		case "j", "down":
			if s.pickSel < len(m.accounts)-1 {
				s.pickSel++
			}
		case "k", "up":
			if s.pickSel > 0 {
				s.pickSel--
			}
		case "enter":
			s.picking = false
			sess, ok := m.sessionByID(s.pickFor)
			if !ok || s.pickSel >= len(m.accounts) {
				return m, nil
			}
			a := m.accounts[s.pickSel]
			src := m.src
			return m, m.action("moved "+shortID(sess.ID)+" to "+a.Label, "move session", func(ctx context.Context) error {
				return src.MoveSession(ctx, sess.ID, a.ID)
			})
		}
		return m, nil
	}

	rows := m.sessionRows()
	switch key {
	case "j", "down":
		if s.sel < len(rows)-1 {
			s.sel++
		}
	case "k", "up":
		if s.sel > 0 {
			s.sel--
		}
	case "enter", " ":
		if s.sel >= len(rows) {
			return m, nil
		}
		r := rows[s.sel]
		if r.session < 0 {
			s.collapsed = toggled(s.collapsed, r.project)
		} else {
			s.expanded = toggled(s.expanded, m.sess.list[r.session].ID)
		}
	case "e":
		m.toggleExpandAll()
	case "w":
		s.window = (s.window + 1) % len(sessionWindows)
		return m.refetchSessions()
	case "m":
		sess, ok := m.selectedSession()
		if !ok || len(m.accounts) == 0 {
			return m, nil
		}
		s.picking = true
		s.pickFor = sess.ID
		s.pickSel = 0
		target := sess.MovedTo
		if target == "" {
			target = sess.AccountID
		}
		for i, a := range m.accounts {
			if a.ID == target {
				s.pickSel = i
			}
		}
	case "x":
		sess, ok := m.selectedSession()
		if !ok || sess.MovedTo == "" {
			return m, nil
		}
		src := m.src
		return m, m.action("cleared move for "+shortID(sess.ID), "clear move", func(ctx context.Context) error {
			return src.MoveSession(ctx, sess.ID, "")
		})
	}
	return m, nil
}

// toggleExpandAll opens every project and session, or, when everything is
// already open, closes them all.
func (m *Model) toggleExpandAll() {
	all := true
	for _, g := range m.sessionGroups() {
		if m.sess.collapsed[g.key] {
			all = false
		}
		for _, i := range g.sessions {
			if !m.sess.expanded[m.sess.list[i].ID] {
				all = false
			}
		}
	}
	m.sess.collapsed = map[string]bool{}
	m.sess.expanded = map[string]bool{}
	if all {
		for _, g := range m.sessionGroups() {
			m.sess.collapsed[g.key] = true
		}
		m.sess.sel = min(m.sess.sel, max(0, len(m.sessionRows())-1))
		return
	}
	for _, s := range m.sess.list {
		m.sess.expanded[s.ID] = true
	}
}

func toggled(set map[string]bool, k string) map[string]bool {
	if set == nil {
		set = map[string]bool{}
	}
	if set[k] {
		delete(set, k)
	} else {
		set[k] = true
	}
	return set
}

func (m Model) sessionsFooter() []string {
	if m.sess.picking {
		return []string{"enter move here", "j/k select", "esc cancel"}
	}
	return []string{"enter open/close", "e expand all", "m move", "x clear move", "w window", "j/k select"}
}

func (m Model) viewSessions(h int) string {
	th := m.th
	win := sessionWindows[m.sess.window].label
	var lines []string
	head := fmt.Sprintf("  %d live sessions  ·  project spend over %s", len(m.sess.list), th.bold(win))
	if m.sess.err != "" {
		head += "  " + th.bad(truncate(m.sess.err, 60))
	}
	lines = append(lines, head, "")

	if m.sess.picking {
		return strings.Join(append(lines, m.viewSessionPicker()...), "\n")
	}
	if len(m.sess.list) == 0 {
		lines = append(lines, "  "+th.dim("no sessions in the last 24h"))
		return strings.Join(lines, "\n")
	}

	rows := m.sessionRows()
	groups := map[string]sessGroup{}
	for _, g := range m.sessionGroups() {
		groups[g.key] = g
	}
	selLine := 0
	for ri, r := range rows {
		cursor := "  "
		if ri == m.sess.sel {
			cursor = th.accent("› ")
			selLine = len(lines)
		}
		if r.session < 0 {
			g := groups[r.project]
			arrow := "▾"
			if m.sess.collapsed[r.project] {
				arrow = "▸"
			}
			name := g.name
			if r.project == "" {
				name = "unattributed"
			}
			// cursor 2, arrow 2, live 8, gap 3, cost 10, " / 30d" 6.
			nameW := min(32, max(10, m.width-33))
			lines = append(lines, cursor+arrow+" "+th.bold(padRight(name, nameW))+" "+
				th.dim(fmt.Sprintf("%3d live", len(g.sessions)))+"   "+
				padLeft(formatCost(g.spend), 10)+th.dim(" / "+win))
			continue
		}
		s := m.sess.list[r.session]
		lines = append(lines, cursor+"  "+m.sessionLine(s))
		if m.sess.expanded[s.ID] {
			for _, d := range m.sessionDetail(s) {
				lines = append(lines, "        "+d)
			}
		}
	}

	// Keep the cursor on screen: scroll so the selected line is visible.
	if over := selLine - (h - 1); over > 0 && len(lines) > h {
		lines = append(lines[:2], lines[2+over:]...)
	}
	return strings.Join(lines, "\n")
}

// sessionCols sizes the session line's variable columns to the terminal: the
// folder goes first when narrow, then branch and account shrink. Age and cost
// always survive, since they are what a glance is for.
func sessionCols(width int) (branch, folder, acct int) {
	// cursor+indent 4, arrow 2, id 8, gaps, move marker 2, age 8, cost 10.
	avail := width - 41
	switch {
	case avail >= 68:
		return 18, min(avail-40, 40), 22
	case avail >= 30:
		b := min(18, avail*2/5)
		return b, 0, avail - b
	default:
		b := max(6, avail/3)
		return b, 0, max(6, avail-b)
	}
}

func (m Model) sessionLine(s view.Session) string {
	th := m.th
	arrow := "▸"
	if m.sess.expanded[s.ID] {
		arrow = "▾"
	}
	acctID, moved := s.AccountID, "  "
	if s.MovedTo != "" {
		acctID, moved = s.MovedTo, th.warn(" ⇢")
	}
	branch := s.Branch
	if branch == "" {
		branch = "-"
	}
	bw, fw, aw := sessionCols(m.width)
	line := arrow + " " + th.dim(shortID(s.ID)) + "  " + padRight(branch, bw) + " "
	if fw > 0 {
		folder := tailPath(s.Cwd, fw)
		if folder == "" {
			folder = "-"
		}
		line += th.dim(padRight(folder, fw)) + " "
	}
	return line + th.identity(acctID, padRight(m.accountLabel(acctID), aw)) + moved + " " +
		padLeft(formatAgo(m.now.UnixMilli()-s.LastSeen), 8) + "  " + padLeft(formatCost(s.CostMicros), 10)
}

func (m Model) sessionDetail(s view.Session) []string {
	th := m.th
	kv := func(k, v string) string {
		if v == "" {
			v = "-"
		}
		return th.dim(padRight(k, 10)) + v
	}
	device := s.DeviceID
	if len(device) > 12 {
		device = device[:12]
	}
	out := []string{
		kv("session", s.ID),
		kv("folder", s.Cwd),
		kv("git root", s.GitRoot),
		kv("remote", s.Remote),
		kv("machine", device),
		kv("client", s.ClientVersion),
		kv("models", strings.Join(s.Models, ", ")),
		kv("seen", formatClock(s.FirstSeen, m.loc)+" → "+formatClock(s.LastSeen, m.loc)),
		kv("tokens", fmt.Sprintf("%d req · in %s · out %s · cache r %s w %s",
			s.Requests, formatTokens(s.InputTokens), formatTokens(s.OutputTokens),
			formatTokens(s.CacheReadTokens), formatTokens(s.CacheWriteTokens))),
	}
	if s.MovedTo != "" {
		out = append(out, kv("moved to", m.accountLabel(s.MovedTo)+th.dim("  (x clears)")))
	}
	accts := slices.Clone(s.Accounts)
	slices.SortFunc(accts, func(a, b view.SessionAccount) int { return cmp.Compare(a.FirstAt, b.FirstAt) })
	// indent 8, key 10, requests 11, cost 10, times 13.
	lw := min(30, max(10, m.width-53))
	for i, a := range accts {
		k := ""
		if i == 0 {
			k = "accounts"
		}
		out = append(out, kv(k, padRight(m.accountLabel(a.AccountID), lw)+
			th.dim(fmt.Sprintf(" %5d req ", a.Requests))+padLeft(formatCost(a.CostMicros), 10)+
			th.dim("  "+formatClock(a.FirstAt, m.loc)+"–"+formatClock(a.LastAt, m.loc))))
	}
	return out
}

func (m Model) viewSessionPicker() []string {
	th := m.th
	s, _ := m.sessionByID(m.sess.pickFor)
	lines := []string{"  " + th.bold("move session "+shortID(m.sess.pickFor)+" to:"), ""}
	for i, a := range m.accounts {
		cursor := "    "
		if i == m.sess.pickSel {
			cursor = "  " + th.accent("› ")
		}
		note := ""
		if a.ID == s.AccountID {
			note = th.dim("  (current)")
		}
		if a.ID == s.MovedTo {
			note = th.warn("  (moved here)")
		}
		lines = append(lines, cursor+th.identity(a.ID, a.Label)+th.dim(fmt.Sprintf("  p%d", a.Priority))+note)
	}
	return lines
}

// shortID is the first block of a session uuid, enough to tell sessions apart
// at a glance.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// tailPath keeps the end of a path, which is the part that identifies it.
func tailPath(p string, width int) string {
	r := []rune(p)
	if len(r) <= width {
		return p
	}
	return "…" + string(r[len(r)-width+1:])
}

// formatAgo renders how long ago something happened, coarsely.
func formatAgo(deltaMS int64) string {
	d := time.Duration(deltaMS) * time.Millisecond
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}
