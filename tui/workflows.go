package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"agenttui/protocol"
)

// Dynamic workflows (protocol/workflows.go, after Claude Code's
// /workflows). The backend runs the script; the UI shows it:
//
//   - a row in the transcript when a run starts, is paused, resumed,
//     stopped, completes or fails;
//   - a footer line while runs are going ("1 workflow running · 12/41
//     agents · /workflows to view");
//   - /workflows: the session's runs and the saved workflows; Enter opens
//     a run with its phases, agents and log, where Enter on an agent
//     shows that agent's thread, and p / r / x / R / s / f pause, resume,
//     stop, restart, save and forget the run.

// wfState is what the UI knows of the session's workflows.
type wfState struct {
	runs  map[string]*wfRun
	saved []protocol.SavedWorkflow
	view  *wfView
}

type wfRun struct {
	run    protocol.WorkflowRun
	agents map[int]protocol.WorkflowAgent
	// full: agents holds the whole list (the run started, or its list
	// started over, while the UI watched, or the backend sent it).
	full bool
	logs []string
}

// wfView is the /workflows overlay: the list of runs, or one run.
type wfView struct {
	runID string // "" is the list
	sel   int    // selected run, or agent row of the open run
	// confirm is the action ("restart" or "forget") and run a first key
	// press asked for: both throw work away, so they take a second press.
	confirm wfConfirm
}

type wfConfirm struct{ action, runID string }

const wfMaxLogs = 200

func (m *model) wfRun(id string) *wfRun {
	if m.wf.runs == nil {
		m.wf.runs = map[string]*wfRun{}
	}
	r := m.wf.runs[id]
	if r == nil {
		r = &wfRun{agents: map[int]protocol.WorkflowAgent{}}
		m.wf.runs[id] = r
	}
	return r
}

// restoreWorkflows starts the list over from what the backend says the
// session's runs are (SessionConfigured.Workflows).
func (m *model) restoreWorkflows(list []protocol.WorkflowRun) {
	m.wf = wfState{}
	for _, run := range list {
		m.wfRun(run.ID).run = run
	}
}

// wfOrder is the runs, most recently started first.
func (m *model) wfOrder() []*wfRun {
	out := make([]*wfRun, 0, len(m.wf.runs))
	for _, r := range m.wf.runs {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].run, out[j].run
		if !a.StartedAt.Equal(b.StartedAt) {
			return a.StartedAt.After(b.StartedAt)
		}
		return a.ID > b.ID
	})
	return out
}

func (m *model) onWorkflowUpdated(e protocol.WorkflowUpdated) {
	if m.replaying {
		// Saved history holds the status changes: each is a row. What
		// the runs are now comes with SessionConfigured.
		m.commit(m.workflowRow(e.Run))
		return
	}
	known := m.wf.runs[e.Run.ID] != nil
	r := m.wfRun(e.Run.ID)
	prev := r.run
	r.run = e.Run
	if e.Reset || !known && e.Run.Execution <= 1 && e.Run.Status == protocol.WorkflowRunning {
		// The list starts here: everything about it will have been seen.
		if e.Reset {
			r.agents = map[int]protocol.WorkflowAgent{}
		}
		r.full = true
	}
	for _, a := range e.Agents {
		r.agents[a.Seq] = a
	}
	for _, l := range e.Logs {
		r.logs = append(r.logs, l)
	}
	if len(r.logs) > wfMaxLogs {
		r.logs = append([]string(nil), r.logs[len(r.logs)-wfMaxLogs:]...)
	}
	if !known || prev.Status != e.Run.Status || prev.Execution != e.Run.Execution {
		m.commit(m.workflowRow(e.Run))
	}
	if w := strings.TrimSpace(e.Warning); w != "" {
		m.commit(warningCell(m.st, w+" /workflows shows it and can pause or stop it."))
	}
	m.clampWorkflowView()
}

func (m *model) onWorkflowList(e protocol.WorkflowList) {
	if m.replaying {
		return
	}
	m.wf.saved = e.Saved
	listed := map[string]bool{}
	for _, run := range e.Runs {
		listed[run.ID] = true
		m.wfRun(run.ID).run = run
	}
	for id := range m.wf.runs {
		if !listed[id] {
			delete(m.wf.runs, id) // forgotten
		}
	}
	if r := m.wf.runs[e.RunID]; r != nil && e.RunID != "" {
		r.agents = map[int]protocol.WorkflowAgent{}
		for _, a := range e.Agents {
			r.agents[a.Seq] = a
		}
		r.full = true
		if len(e.Logs) > 0 {
			r.logs = e.Logs
		}
	}
	m.clampWorkflowView()
}

// workflowRow is the transcript row for a status change.
func (m *model) workflowRow(run protocol.WorkflowRun) Cell {
	st := m.st
	name := S(sanitizeLine(run.Name), st.Accent)
	counts := func() string {
		s := fmt.Sprintf("%d of %s finished", run.Done, plural(run.Agents, "agent"))
		if run.Failed > 0 {
			s += fmt.Sprintf(", %d failed", run.Failed)
		}
		return s
	}
	c := collabCell{}
	switch run.Status {
	case protocol.WorkflowRunning:
		verb := "Started workflow "
		if run.Execution > 1 {
			verb = "Resumed workflow "
			if run.Restarted {
				verb = "Restarted workflow "
			}
		}
		c.title = L(Sp(verb, &st.Bold), name)
		if d := strings.TrimSpace(sanitize(run.Description)); d != "" {
			c.details = append(c.details, L(Sp(truncGraphemes(d, 200), &st.Plain)))
		}
		c.details = append(c.details, L(Sp("runs in the background · /workflows to watch, pause or stop", &st.Dim)))
	case protocol.WorkflowPaused:
		c.title = L(Sp("Paused workflow ", &st.Bold), name)
		c.details = append(c.details, L(Sp(counts()+" · /workflows to resume", &st.Dim)))
	case protocol.WorkflowStopped:
		c.title = L(Sp("Stopped workflow ", &st.Bold), name)
		c.details = append(c.details, L(Sp(counts()+" · it can still be resumed from /workflows", &st.Dim)))
	case protocol.WorkflowCompleted:
		c.title = L(Sp("Workflow ", &st.Bold), name, Sp(" completed", &st.Bold))
		c.details = append(c.details, L(Sp(workflowTotals(run), &st.Dim)))
		if p := workflowPhaseLine(run); p != "" {
			c.details = append(c.details, L(Sp(p, &st.Dim)))
		}
	case protocol.WorkflowFailed:
		c.title = L(Sp("Workflow ", &st.Bold), name, S(" failed", st.RedB))
		if e := strings.TrimSpace(sanitize(run.Error)); e != "" {
			c.details = append(c.details, L(Sp(truncGraphemes(e, 400), &st.Red)))
		}
		c.details = append(c.details, L(Sp(counts()+" · finished agents are kept for a resume", &st.Dim)))
	default:
		c.title = L(Sp("Workflow ", &st.Bold), name, Sp(" "+sanitizeLine(run.Status), &st.Dim))
	}
	return c
}

// workflowTotals is "41 agents · 8 reused · 2 failed · 50.5K tokens · 1m 12s".
func workflowTotals(run protocol.WorkflowRun) string {
	parts := []string{plural(run.Agents, "agent")}
	if run.Replayed > 0 {
		parts = append(parts, fmt.Sprintf("%d reused", run.Replayed))
	}
	if run.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", run.Failed))
	}
	if run.Tokens > 0 {
		parts = append(parts, compactCount(run.Tokens)+" tokens")
	}
	if !run.StartedAt.IsZero() && run.FinishedAt.After(run.StartedAt) && run.Execution <= 1 {
		parts = append(parts, fmtElapsed(run.FinishedAt.Sub(run.StartedAt)))
	}
	return strings.Join(parts, " · ")
}

func workflowPhaseLine(run protocol.WorkflowRun) string {
	var parts []string
	for _, p := range run.Phases {
		if p.Agents > 0 {
			parts = append(parts, fmt.Sprintf("%s %d/%d", sanitizeLine(p.Title), p.Done, p.Agents))
		}
	}
	return strings.Join(parts, " · ")
}

// workflowsSummary is the footer text, "" when no run is going.
func (m *model) workflowsSummary() string {
	var running []*wfRun
	for _, r := range m.wf.runs {
		if r.run.Status == protocol.WorkflowRunning {
			running = append(running, r)
		}
	}
	switch len(running) {
	case 0:
		return ""
	case 1:
		r := running[0].run
		return fmt.Sprintf("workflow %s running · %d/%s · /workflows to view", sanitizeLine(r.Name), r.Done+r.Failed, plural(r.Agents, "agent"))
	}
	return fmt.Sprintf("%d workflows running · /workflows to view", len(running))
}

// --- /workflows ------------------------------------------------------------

func (m *model) openWorkflows() tea.Cmd {
	m.closePopups()
	m.wf.view = &wfView{}
	m.submit(protocol.ListWorkflows{}) // old runs and the saved workflows
	return nil
}

func (m *model) clampWorkflowView() {
	v := m.wf.view
	if v == nil {
		return
	}
	n := len(m.wf.runs)
	if v.runID != "" {
		r := m.wf.runs[v.runID]
		if r == nil {
			v.runID, v.sel = "", 0 // forgotten while open
		} else {
			n = len(r.agents)
		}
	}
	v.sel = max(0, min(v.sel, n-1))
}

func wfStatusSpan(st *Styles, status string) Span {
	switch status {
	case protocol.WorkflowRunning:
		return Sp("●", &st.Accent)
	case protocol.WorkflowCompleted:
		return Sp("✓", &st.Green)
	case protocol.WorkflowFailed:
		return Sp("✗", &st.Red)
	case protocol.WorkflowPaused:
		return Sp("‖", &st.Yellow)
	}
	return Sp("■", &st.Dim) // stopped
}

func wfAgentSpan(st *Styles, a protocol.WorkflowAgent) Span {
	switch a.Status {
	case protocol.WorkflowAgentRunning:
		return Sp("●", &st.Accent)
	case protocol.WorkflowAgentWaiting:
		return Sp("◷", &st.Yellow)
	case protocol.WorkflowAgentDone:
		if a.Replayed {
			return Sp("↺", &st.Green)
		}
		return Sp("✓", &st.Green)
	case protocol.WorkflowAgentFailed:
		return Sp("✗", &st.Red)
	case protocol.WorkflowAgentInterrupted:
		return Sp("■", &st.Dim)
	}
	return Sp("○", &st.Dim) // queued
}

func (m *model) workflowLines(w, maxH int) []Line {
	v := m.wf.view
	var out []Line
	if r := m.wf.runs[v.runID]; v.runID != "" && r != nil {
		out = m.workflowRunLines(r, w, maxH)
	} else {
		out = m.workflowListLines(w, maxH)
	}
	for i := range out {
		out[i] = out[i].Truncate(w)
	}
	return out
}

func (m *model) workflowListLines(w, maxH int) []Line {
	st, v := m.st, m.wf.view
	out := []Line{{}, L(P("  "), Sp("Workflows", &st.Bold)),
		L(P("  "), Sp("Scripts that fan work out over many agents, in the background.", &st.Dim)), {}}
	runs := m.wfOrder()
	if len(runs) == 0 {
		out = append(out, L(P("  "), Sp("No workflow has run in this session. Ask for one in your own words (\"use a workflow\").", &st.Italic)))
	}
	nameW := 0
	for _, r := range runs {
		nameW = max(nameW, strw(sanitizeLine(r.run.Name)))
	}
	// Room for the saved list and the hints below.
	room := max(3, maxH-len(out)-4-min(len(m.wf.saved), 5)-2)
	lo, hi := window(len(runs), v.sel, room)
	for i := lo; i < hi; i++ {
		run := runs[i].run
		cursor, nameSt := "  ", st.Plain
		if i == v.sel {
			cursor, nameSt = "› ", st.Accent
		}
		name := sanitizeLine(run.Name)
		l := L(S(cursor, nameSt), wfStatusSpan(st, run.Status), P(" "), S(name, nameSt),
			P(strings.Repeat(" ", nameW-strw(name)+2)), Sp(fmt.Sprintf("%-9s", run.Status), &st.Dim), P("  "))
		progress := fmt.Sprintf("%d/%s", run.Done+run.Failed, plural(run.Agents, "agent"))
		if run.Status == protocol.WorkflowCompleted {
			progress = plural(run.Agents, "agent")
		}
		if run.Failed > 0 {
			progress += fmt.Sprintf(", %d failed", run.Failed)
		}
		l = append(l, Sp(progress, &st.Plain))
		if run.Status == protocol.WorkflowRunning {
			if p := currentPhase(run); p != "" {
				l = append(l, Sp("  "+p, &st.Dim))
			}
		} else if !run.UpdatedAt.IsZero() {
			l = append(l, Sp("  "+fmtAgo(time.Since(run.UpdatedAt)), &st.Dim))
		}
		out = append(out, l)
	}
	if hi < len(runs) {
		out = append(out, L(P("    "), Sp(fmt.Sprintf("… %d more", len(runs)-hi), &st.Dim)))
	}
	if len(m.wf.saved) > 0 {
		out = append(out, Line{}, L(P("  "), Sp("Saved", &st.Bold), Sp("  run one with its slash command", &st.Dim)))
		for i, s := range m.wf.saved {
			if i == 5 {
				out = append(out, L(P("    "), Sp(fmt.Sprintf("… %d more", len(m.wf.saved)-i), &st.Dim)))
				break
			}
			l := L(P("    "), Sp("/"+sanitizeLine(s.Name), &st.Accent), Sp("  "+sanitizeLine(s.Scope), &st.Magenta))
			if s.Error != "" {
				l = append(l, Sp("  cannot run: "+sanitizeLine(s.Error), &st.Red))
			} else if s.Description != "" {
				l = append(l, Sp("  "+sanitizeLine(s.Description), &st.Dim))
			}
			out = append(out, l)
		}
	}
	hint := "esc close"
	if len(runs) > 0 {
		hint = "enter open · " + wfActionHints(runs[v.sel].run) + " · esc close"
	}
	return append(out, Line{}, m.workflowHintLine(hint))
}

// wfActionHints lists the keys that apply to a run in its state.
func wfActionHints(run protocol.WorkflowRun) string {
	var h []string
	if run.Status == protocol.WorkflowRunning {
		h = append(h, "p pause", "x stop")
	} else {
		if run.Resumable {
			h = append(h, "r resume")
		}
		if run.Status == protocol.WorkflowPaused {
			h = append(h, "x stop")
		}
	}
	h = append(h, "R restart", "s save (S: to the project)")
	if run.Status != protocol.WorkflowRunning {
		h = append(h, "f forget")
	}
	return strings.Join(h, " · ")
}

func currentPhase(run protocol.WorkflowRun) string {
	for i := len(run.Phases) - 1; i >= 0; i-- {
		if p := run.Phases[i]; p.Agents > 0 {
			return fmt.Sprintf("%s %d/%d", sanitizeLine(p.Title), p.Done+p.Failed, p.Agents)
		}
	}
	return ""
}

func fmtAgo(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// window is the range of n rows to show in room lines, keeping sel in
// view.
func window(n, sel, room int) (lo, hi int) {
	if n <= room {
		return 0, n
	}
	lo = max(0, min(sel-room/2, n-room))
	return lo, lo + room
}

// rows is a run's agents in the order the script started them.
func (r *wfRun) rows() []protocol.WorkflowAgent {
	out := make([]protocol.WorkflowAgent, 0, len(r.agents))
	for _, a := range r.agents {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

func (m *model) workflowRunLines(r *wfRun, w, maxH int) []Line {
	st, v, run := m.st, m.wf.view, r.run
	title := L(P("  "), Sp("Workflow ", &st.Bold), S(sanitizeLine(run.Name), st.AccentB), P("  "),
		wfStatusSpan(st, run.Status), Sp(" "+run.Status, &st.Plain))
	if run.Execution > 1 {
		title = append(title, Sp(fmt.Sprintf(" · start %d", run.Execution), &st.Dim))
	}
	out := []Line{{}, title}
	if d := strings.TrimSpace(sanitizeLine(run.Description)); d != "" {
		out = append(out, L(P("  "), Sp(d, &st.Dim)))
	}
	totals := fmt.Sprintf("%d/%s", run.Done+run.Failed, plural(run.Agents, "agent"))
	for _, p := range []struct {
		n    int
		what string
	}{{run.Running, "running"}, {run.Queued, "queued"}, {run.Failed, "failed"}, {run.Replayed, "reused"}} {
		if p.n > 0 {
			totals += fmt.Sprintf(" · %d %s", p.n, p.what)
		}
	}
	if run.Tokens > 0 {
		totals += " · " + compactCount(run.Tokens) + " tokens"
	}
	out = append(out, L(P("  "), Sp(totals, &st.Plain)))
	if e := strings.TrimSpace(sanitizeLine(run.Error)); e != "" {
		out = append(out, L(P("  "), Sp(e, &st.Red)))
	}
	out = append(out, Line{})

	// Phases, with a bar each.
	titleW := 0
	for _, p := range run.Phases {
		titleW = max(titleW, strw(sanitizeLine(p.Title)))
	}
	for _, p := range run.Phases {
		mark := Sp("○", &st.Dim)
		switch {
		case p.Running > 0:
			mark = Sp("●", &st.Accent)
		case p.Agents > 0 && p.Done+p.Failed == p.Agents && p.Failed > 0:
			mark = Sp("✗", &st.Red)
		case p.Agents > 0 && p.Done == p.Agents:
			mark = Sp("✓", &st.Green)
		}
		t := sanitizeLine(p.Title)
		l := L(P("  "), mark, P(" "+t+strings.Repeat(" ", titleW-strw(t)+2)))
		l = append(l, progressBar(st, p.Done, p.Failed, p.Agents, 16)...)
		l = append(l, Sp(fmt.Sprintf(" %d/%d", p.Done+p.Failed, p.Agents), &st.Plain))
		if p.Running > 0 {
			l = append(l, Sp(fmt.Sprintf("  %d running", p.Running), &st.Dim))
		}
		if p.Failed > 0 {
			l = append(l, Sp(fmt.Sprintf("  %d failed", p.Failed), &st.Red))
		}
		out = append(out, l)
	}
	if len(run.Phases) > 0 {
		out = append(out, Line{})
	}

	// Agents, a window around the selected one.
	rows := r.rows()
	var logLines []Line
	if n := len(r.logs); n > 0 {
		logLines = append(logLines, Line{}, L(P("  "), Sp("Log", &st.Bold)))
		for _, l := range r.logs[max(0, n-3):] {
			logLines = append(logLines, L(P("    "), Sp(sanitizeLine(l), &st.Dim)))
		}
	}
	room := max(3, maxH-len(out)-len(logLines)-4)
	head := L(P("  "), Sp("Agents", &st.Bold))
	if !r.full && len(rows) < run.Agents {
		head = append(head, Sp(fmt.Sprintf("  %d of %d loaded…", len(rows), run.Agents), &st.Dim))
	}
	out = append(out, head)
	if len(rows) == 0 {
		out = append(out, L(P("    "), Sp("None yet.", &st.Italic)))
	}
	labelW := 0
	lo, hi := window(len(rows), v.sel, room)
	for _, a := range rows[lo:hi] {
		labelW = max(labelW, strw(sanitizeLine(a.Label)))
	}
	labelW = min(labelW, max(12, w-40))
	if lo > 0 {
		out = append(out, L(P("    "), Sp(fmt.Sprintf("… %d above", lo), &st.Dim)))
	}
	for i := lo; i < hi; i++ {
		a := rows[i]
		cursor, labelSt := "  ", st.Plain
		if i == v.sel {
			cursor, labelSt = "› ", st.Accent
		}
		label := takeWidth(sanitizeLine(a.Label), labelW)
		l := L(S(cursor, labelSt), wfAgentSpan(st, a), Sp(fmt.Sprintf(" #%-3d ", a.Seq), &st.Dim), S(label, labelSt),
			P(strings.Repeat(" ", labelW-strw(label)+2)))
		status := a.Status
		if a.Replayed {
			status = "reused"
		}
		l = append(l, Sp(status, &st.Dim))
		if a.Phase != "" {
			l = append(l, Sp("  "+sanitizeLine(a.Phase), &st.Dim))
		}
		if a.Error != "" {
			l = append(l, Sp("  "+sanitizeLine(a.Error), &st.Red))
		}
		out = append(out, l)
	}
	if hi < len(rows) {
		out = append(out, L(P("    "), Sp(fmt.Sprintf("… %d below", len(rows)-hi), &st.Dim)))
	}
	out = append(out, logLines...)
	hint := wfActionHints(run) + " · esc back"
	if len(rows) > 0 {
		hint = "enter watch agent · " + hint
	}
	return append(out, Line{}, m.workflowHintLine(hint))
}

// workflowHintLine is the keys line, or the question a first press of R
// or f asked.
func (m *model) workflowHintLine(hint string) Line {
	st, c := m.st, m.wf.view.confirm
	r := m.wf.runs[c.runID]
	if r == nil {
		return L(P("  "), Sp(hint, &st.Dim))
	}
	name := sanitizeLine(r.run.Name)
	if c.action == protocol.WorkflowForget {
		return L(P("  "), Sp("Press f again to forget "+name+": its script and the results of its agents are deleted.", &st.Yellow))
	}
	return L(P("  "), Sp("Press R again to restart "+name+" from scratch: the results of its finished agents are not reused.", &st.Yellow))
}

// progressBar is done (green), failed (red) and the rest of total, in
// width cells.
func progressBar(st *Styles, done, failed, total, width int) []Span {
	if total <= 0 {
		return []Span{Sp(strings.Repeat("░", width), &st.Dim)}
	}
	d := done * width / total
	f := failed * width / total
	if failed > 0 && f == 0 {
		f = 1
	}
	d = min(d, width-f)
	var out []Span
	add := func(n int, s string, style *lipgloss.Style) {
		if n > 0 {
			out = append(out, Sp(strings.Repeat(s, n), style))
		}
	}
	add(d, "█", &st.Green)
	add(f, "█", &st.Red)
	add(width-d-f, "░", &st.Dim)
	return out
}

func (m *model) handleWorkflowKey(k tea.KeyPressMsg, act string) tea.Cmd {
	v := m.wf.view
	asked := v.confirm
	v.confirm = wfConfirm{} // any other key takes the question back
	runs := m.wfOrder()
	var run *wfRun
	var rows []protocol.WorkflowAgent
	n := len(runs)
	if v.runID != "" {
		if run = m.wf.runs[v.runID]; run == nil {
			v.runID = ""
			return nil
		}
		rows = run.rows()
		n = len(rows)
	} else if v.sel < len(runs) {
		run = runs[v.sel]
	}
	switch act {
	case "list.move_up":
		if n > 0 {
			v.sel = (v.sel + n - 1) % n
		}
		return nil
	case "list.move_down":
		if n > 0 {
			v.sel = (v.sel + 1) % n
		}
		return nil
	case "list.jump_top":
		v.sel = 0
		return nil
	case "list.jump_bottom":
		v.sel = max(0, n-1)
		return nil
	case "list.page_up":
		v.sel = max(0, v.sel-10)
		return nil
	case "list.page_down":
		v.sel = max(0, min(n-1, v.sel+10))
		return nil
	case "list.accept":
		if v.runID == "" {
			if run != nil {
				v.runID, v.sel = run.run.ID, 0
				if !run.full {
					m.submit(protocol.ListWorkflows{RunID: run.run.ID})
				}
			}
			return nil
		}
		if v.sel < len(rows) {
			a := rows[v.sel]
			if a.ThreadID == "" || m.agents.byID[a.ThreadID] == nil {
				why := "has no transcript: it has not started yet"
				if a.Replayed {
					why = "was not run again: its result was reused from before the pause"
				} else if a.ThreadID != "" {
					why = "ran before this session was opened here, so its transcript is not loaded"
				}
				m.commit(infoCell(m.st, fmt.Sprintf("Agent #%d (%s) %s.", a.Seq, a.Label, why)))
				return nil
			}
			m.wf.view = nil
			return m.selectThread(a.ThreadID)
		}
		return nil
	case "list.cancel":
		if v.runID != "" {
			// Back to the list, on the run that was open.
			id := v.runID
			v.runID, v.sel = "", 0
			for i, r := range m.wfOrder() {
				if r.run.ID == id {
					v.sel = i
				}
			}
			return nil
		}
		m.wf.view = nil
		return nil
	}
	key := k.String()
	if key == "ctrl+c" {
		m.wf.view = nil
		return nil
	}
	if run == nil {
		return nil
	}
	control := func(action, scope string) {
		m.submit(protocol.WorkflowControl{RunID: run.run.ID, Action: action, Scope: scope})
	}
	confirmed := func(action string) {
		if want := (wfConfirm{action, run.run.ID}); asked != want {
			v.confirm = want
			return
		}
		control(action, "")
	}
	running := run.run.Status == protocol.WorkflowRunning
	switch key {
	case "p":
		if running {
			control(protocol.WorkflowPause, "")
		}
	case "r":
		if !running && run.run.Resumable {
			control(protocol.WorkflowResume, "")
		}
	case "x":
		if running || run.run.Status == protocol.WorkflowPaused {
			control(protocol.WorkflowStop, "")
		}
	case "R", "shift+r":
		confirmed(protocol.WorkflowRestart)
	case "s":
		control(protocol.WorkflowSave, "user")
	case "S", "shift+s":
		control(protocol.WorkflowSave, "project")
	case "f":
		if !running {
			confirmed(protocol.WorkflowForget)
		}
	}
	return nil
}
