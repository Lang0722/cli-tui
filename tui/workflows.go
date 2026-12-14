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
//   - a footer line while runs are going ("workflow audit running ·
//     12/41 agents · /workflows to view");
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
	runID string // the open run; "" is the list
	// The list's cursor is on a run, not on a row: a run that starts
	// while the list is open moves the rows, and the next key must still
	// act on the run the user chose. listSel is where that run was, for
	// when it is gone.
	cursor  string
	listSel int
	sel     int // the agent row of the open run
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

// cleanRun makes a run's free-form fields safe to draw. Statuses are
// compared with the protocol's constants, which sanitizing leaves alone;
// anything else a backend puts there must not reach the screen raw.
func cleanRun(run protocol.WorkflowRun) protocol.WorkflowRun {
	run.Status, run.Halting = sanitizeLine(run.Status), sanitizeLine(run.Halting)
	return run
}

// wfOlder reports whether run a is a state from before run b: an earlier
// start, or the same start at an earlier moment.
func wfOlder(a, b protocol.WorkflowRun) bool {
	if a.Execution != b.Execution {
		return a.Execution < b.Execution
	}
	return a.UpdatedAt.Before(b.UpdatedAt)
}

// wfStatusLabel is the status as shown: a run being paused or stopped is
// still running, and says so.
func wfStatusLabel(run protocol.WorkflowRun) string {
	if run.Status == protocol.WorkflowRunning {
		switch run.Halting {
		case protocol.WorkflowPaused:
			return "pausing"
		case protocol.WorkflowStopped:
			return "stopping"
		}
	}
	return run.Status
}

// restoreWorkflows starts the list over from what the backend says the
// session's runs are (SessionConfigured.Workflows).
func (m *model) restoreWorkflows(list []protocol.WorkflowRun) {
	m.wf = wfState{}
	for _, run := range list {
		m.wfRun(run.ID).run = cleanRun(run)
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
	e.Run = cleanRun(e.Run)
	warn := func() {
		if w := strings.TrimSpace(e.Warning); w != "" {
			m.commit(warningCell(m.st, w+" /workflows shows it and can pause or stop it."))
		}
	}
	if m.replaying {
		// Saved history holds the status changes: each is a row. What
		// the runs are now comes with SessionConfigured.
		m.commit(m.workflowRow(e.Run))
		warn()
		return
	}
	// A status change is a row, whether it happens now or is the record
	// of one from the turn that is being caught up with.
	if e.Transition {
		m.commit(m.workflowRow(e.Run))
	}
	warn()
	r, known := m.wf.runs[e.Run.ID]
	if known && wfOlder(e.Run, r.run) {
		return // such a record: what the run is now is already known
	}
	r = m.wfRun(e.Run.ID)
	r.run = e.Run
	switch {
	case e.Reset:
		// The list starts over here: everything about it will be seen.
		r.agents = map[int]protocol.WorkflowAgent{}
		r.full = true
	case !known && e.Transition && e.Run.Execution <= 1 && e.Run.Status == protocol.WorkflowRunning:
		r.full = true // a run that starts while the UI watches
	}
	for _, a := range e.Agents {
		a.Status = sanitizeLine(a.Status)
		r.agents[a.Seq] = a
	}
	r.logs = append(r.logs, e.Logs...)
	if len(r.logs) > wfMaxLogs {
		r.logs = append([]string(nil), r.logs[len(r.logs)-wfMaxLogs:]...)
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
		run = cleanRun(run)
		listed[run.ID] = true
		if r, known := m.wf.runs[run.ID]; known && wfOlder(run, r.run) {
			continue // the list was taken before the update that is held
		}
		m.wfRun(run.ID).run = run
	}
	for id, r := range m.wf.runs {
		// Not listed: forgotten. A run that is going cannot have been: a
		// list without it was taken before it started.
		if !listed[id] && r.run.Status != protocol.WorkflowRunning {
			delete(m.wf.runs, id)
		}
	}
	if r := m.wf.runs[e.RunID]; r != nil && e.RunID != "" {
		r.agents = map[int]protocol.WorkflowAgent{}
		for _, a := range e.Agents {
			a.Status = sanitizeLine(a.Status)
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

// listIndex is the row of the run the list's cursor is on. When that run
// is gone (or the list was empty so far) the cursor takes the run that is
// now at its place.
func (v *wfView) listIndex(runs []*wfRun) int {
	for i, r := range runs {
		if r.run.ID == v.cursor {
			v.listSel = i
			return i
		}
	}
	v.listSel = max(0, min(v.listSel, len(runs)-1))
	v.cursor = ""
	if len(runs) > 0 {
		v.cursor = runs[v.listSel].run.ID
	}
	return v.listSel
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
		return fmt.Sprintf("workflow %s %s · %d/%s · /workflows to view", sanitizeLine(r.Name), wfStatusLabel(r), r.Done+r.Failed, plural(r.Agents, "agent"))
	}
	return fmt.Sprintf("%d workflows running · /workflows to view", len(running))
}

// --- /workflows ------------------------------------------------------------

func (m *model) openWorkflows() tea.Cmd {
	m.closePopups()
	m.wf.view = &wfView{}
	m.wf.view.listIndex(m.wfOrder())   // the cursor is on a run from the start
	m.submit(protocol.ListWorkflows{}) // old runs and the saved workflows
	return nil
}

func (m *model) clampWorkflowView() {
	v := m.wf.view
	if v == nil {
		return
	}
	if v.runID == "" {
		v.listIndex(m.wfOrder()) // the first runs to come take the cursor
		return
	}
	r := m.wf.runs[v.runID]
	if r == nil {
		v.cursor, v.runID, v.sel = v.runID, "", 0 // forgotten while open
		return
	}
	v.sel = max(0, min(v.sel, len(r.agents)-1))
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

// The views are laid out against maxH, the lines the overlay may take:
// the title, the selected row and the keys are always there, and what is
// only nice to have (a subtitle, the saved list, phases, the log) is
// given the lines that are left, most useful first.

func (m *model) workflowListLines(w, maxH int) []Line {
	st, v := m.st, m.wf.view
	runs := m.wfOrder()
	sel := v.listIndex(runs)
	hint := []string{m.wfKey("list.cancel", "esc") + " close"}
	if len(runs) > 0 {
		hint = append(append([]string{m.wfKey("list.accept", "enter") + " open"}, wfActionHints(runs[sel].run)...), hint...)
	}
	foot := m.workflowHintLines(hint, w)
	// Always: blank, title, blank, at least one row, blank, the keys.
	left := maxH - 4 - len(foot) - 1
	rows := min(max(len(runs), 1), 3) // up to three rows before anything optional
	left -= rows - 1
	// The saved workflows, as many as fit (five at most).
	nSaved := 0
	if cost := func(n int) int {
		c := 2 + n
		if n < len(m.wf.saved) {
			c++ // "… more"
		}
		return c
	}; len(m.wf.saved) > 0 {
		for nSaved = min(len(m.wf.saved), 5); nSaved > 0 && cost(nSaved) > left; nSaved-- {
		}
		if nSaved > 0 {
			left -= cost(nSaved)
		}
	}
	subtitle := left > 0
	if subtitle {
		left--
	}
	room := max(1, rows+left)
	if len(runs) > room {
		room = max(1, room-1) // "… more"
	}

	out := []Line{{}, L(P("  "), Sp("Workflows", &st.Bold))}
	if subtitle {
		out = append(out, L(P("  "), Sp("Scripts that fan work out over many agents, in the background.", &st.Dim)))
	}
	out = append(out, Line{})
	if len(runs) == 0 {
		out = append(out, L(P("  "), Sp("No workflow has run in this session. Ask for one in your own words (\"use a workflow\").", &st.Italic)))
	}
	nameW := 0
	for _, r := range runs {
		nameW = max(nameW, strw(sanitizeLine(r.run.Name)))
	}
	nameW = min(nameW, max(12, w-44))
	lo, hi := window(len(runs), sel, room)
	for i := lo; i < hi; i++ {
		run := runs[i].run
		cursor, nameSt := "  ", st.Plain
		if i == sel {
			cursor, nameSt = "› ", st.Accent
		}
		name := takeWidth(sanitizeLine(run.Name), nameW)
		l := L(S(cursor, nameSt), wfStatusSpan(st, run.Status), P(" "), S(name, nameSt),
			P(strings.Repeat(" ", nameW-strw(name)+2)), Sp(fmt.Sprintf("%-9s", wfStatusLabel(run)), &st.Dim), P("  "))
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
	if n := len(runs) - (hi - lo); n > 0 {
		out = append(out, L(P("    "), Sp(fmt.Sprintf("… %d more", n), &st.Dim)))
	}
	if nSaved > 0 {
		out = append(out, Line{}, L(P("  "), Sp("Saved", &st.Bold), Sp("  run one with its slash command", &st.Dim)))
		for _, s := range m.wf.saved[:nSaved] {
			l := L(P("    "), Sp("/"+sanitizeLine(s.Name), &st.Accent), Sp("  "+sanitizeLine(s.Scope), &st.Magenta))
			if s.Error != "" {
				l = append(l, Sp("  cannot run: "+sanitizeLine(s.Error), &st.Red))
			} else if s.Description != "" {
				l = append(l, Sp("  "+sanitizeLine(s.Description), &st.Dim))
			}
			out = append(out, l)
		}
		if n := len(m.wf.saved) - nSaved; n > 0 {
			out = append(out, L(P("    "), Sp(fmt.Sprintf("… %d more", n), &st.Dim)))
		}
	}
	return append(append(out, Line{}), foot...)
}

// wfKey is the key bound to a list action, as the hints name it.
func (m *model) wfKey(action, fallback string) string {
	if m.keys != nil {
		if k := m.keys.primary(action); k != "" {
			return k
		}
	}
	return fallback
}

// wfActionHints lists the keys that apply to a run in its state.
func wfActionHints(run protocol.WorkflowRun) []string {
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
	return h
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
	rows := r.rows()
	hint := append(wfActionHints(run), m.wfKey("list.cancel", "esc")+" back")
	if len(rows) > 0 {
		hint = append([]string{m.wfKey("list.accept", "enter") + " watch agent"}, hint...)
	}
	foot := m.workflowHintLines(hint, w)
	errLine := strings.TrimSpace(sanitizeLine(run.Error))

	// Always: blank, title, totals, the error, blank, "Agents", a few
	// rows, blank, the keys.
	left := maxH - 5 - len(foot) - 1
	if errLine != "" {
		left--
	}
	agentRows := min(max(len(rows), 1), 3)
	left -= agentRows
	if len(rows) > agentRows {
		left -= 2 // "… above" and "… below"
	}
	take := func(n int) bool {
		if n <= 0 || left < n {
			return false
		}
		left -= n
		return true
	}
	// Then, in this order: the phases (in one line if they do not fit one
	// each), the description, the log, where the script is.
	phases := 0 // 0 none, 1 one line, 2 a line each
	if n := len(run.Phases); n > 0 {
		switch {
		case take(n + 1):
			phases = 2
		case workflowPhaseLine(run) != "" && take(2):
			phases = 1
		}
	}
	desc := strings.TrimSpace(sanitizeLine(run.Description))
	showDesc := desc != "" && take(1)
	nLogs := min(len(r.logs), 3)
	for ; nLogs > 0 && !take(nLogs+2); nLogs-- {
	}
	var extra []Line
	if run.Status != protocol.WorkflowRunning && run.ScriptPath != "" && take(1) {
		note := ""
		if run.Resumable {
			note = "  (an edit counts on resume)"
		}
		extra = append(extra, L(P("  "), Sp("script  ", &st.Dim), Sp(sanitizeLine(tildePath(run.ScriptPath)), &st.Plain), Sp(note, &st.Dim)))
	}
	if res := strings.TrimSpace(sanitizeLine(run.Result)); res != "" && run.Status == protocol.WorkflowCompleted && take(1) {
		extra = append(extra, L(P("  "), Sp("result  ", &st.Dim), Sp(res, &st.Plain)))
	}
	room := max(1, agentRows+max(left, 0))

	title := L(P("  "), Sp("Workflow ", &st.Bold), S(sanitizeLine(run.Name), st.AccentB), P("  "),
		wfStatusSpan(st, run.Status), Sp(" "+wfStatusLabel(run), &st.Plain))
	if run.Execution > 1 {
		title = append(title, Sp(fmt.Sprintf(" · start %d", run.Execution), &st.Dim))
	}
	out := []Line{{}, title}
	if showDesc {
		out = append(out, L(P("  "), Sp(desc, &st.Dim)))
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
	if errLine != "" {
		out = append(out, L(P("  "), Sp(errLine, &st.Red)))
	}
	out = append(out, extra...)
	out = append(out, Line{})

	switch phases {
	case 1:
		out = append(out, L(P("  "), Sp(workflowPhaseLine(run), &st.Dim)), Line{})
	case 2:
		titleW := 0
		for _, p := range run.Phases {
			titleW = max(titleW, strw(sanitizeLine(p.Title)))
		}
		titleW = min(titleW, max(8, w-40))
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
			t := takeWidth(sanitizeLine(p.Title), titleW)
			l := L(P("  "), mark, P(" "+t+strings.Repeat(" ", titleW-strw(t)+2)))
			l = append(l, progressBar(st, p.Done, p.Failed, p.Agents, 16)...)
			l = append(l, Sp(fmt.Sprintf(" %d/%d", p.Done+p.Failed, p.Agents), &st.Plain))
			if p.Running > 0 {
				l = append(l, Sp(fmt.Sprintf("  %d running", p.Running), &st.Dim))
			}
			if p.Failed > 0 {
				l = append(l, Sp(fmt.Sprintf("  %d failed", p.Failed), &st.Red))
			}
			if d := strings.TrimSpace(sanitizeLine(p.Detail)); d != "" {
				l = append(l, Sp("  "+d, &st.Dim))
			}
			out = append(out, l)
		}
		out = append(out, Line{})
	}

	// Agents, a window around the selected one.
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
	if nLogs > 0 {
		out = append(out, Line{}, L(P("  "), Sp("Log", &st.Bold)))
		for _, l := range r.logs[len(r.logs)-nLogs:] {
			out = append(out, L(P("    "), Sp(sanitizeLine(l), &st.Dim)))
		}
	}
	return append(append(out, Line{}), foot...)
}

// workflowHintLines is the keys, or the question a first press of R or f
// asked, on as many lines as the width takes. A key and what it does
// ("f forget") stay on one line.
func (m *model) workflowHintLines(keys []string, w int) []Line {
	st, c := m.st, m.wf.view.confirm
	w = max(w, 20)
	indent := L(P("  "))
	if r := m.wf.runs[c.runID]; r != nil {
		name := sanitizeLine(r.run.Name)
		text := "Press R again to restart " + name + " from scratch: the results of its finished agents are not reused."
		if c.action == protocol.WorkflowForget {
			text = "Press f again to forget " + name + ": its script and the results of its agents are deleted."
		}
		return Wrap(L(Sp(text, &st.Yellow)), w, indent, indent)
	}
	var out []Line
	line := ""
	for _, k := range keys {
		switch {
		case line == "":
			line = k
		case 2+strw(line)+3+strw(k) <= w:
			line += " · " + k
		default:
			out = append(out, L(P("  "), Sp(line, &st.Dim)))
			line = k
		}
	}
	return append(out, L(P("  "), Sp(line, &st.Dim)))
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
	if v.runID != "" {
		if run = m.wf.runs[v.runID]; run == nil {
			v.runID = ""
			return nil
		}
		rows = run.rows()
	} else if len(runs) > 0 {
		run = runs[v.listIndex(runs)]
	}
	// The letters the hints name come first: a keymap that gives one of
	// them to a list action must not make the hint a lie.
	key := k.String()
	if run != nil && m.workflowLetter(key, run, asked) {
		return nil
	}
	// Moving: over the agents of the open run, or over the runs.
	move := func(to func(i, n int) int) {
		if v.runID != "" {
			if n := len(rows); n > 0 {
				v.sel = max(0, min(n-1, to(v.sel, n)))
			}
			return
		}
		if n := len(runs); n > 0 {
			v.listSel = max(0, min(n-1, to(v.listIndex(runs), n)))
			v.cursor = runs[v.listSel].run.ID
		}
	}
	switch act {
	case "list.move_up":
		move(func(i, n int) int { return (i + n - 1) % n })
		return nil
	case "list.move_down":
		move(func(i, n int) int { return (i + 1) % n })
		return nil
	case "list.jump_top":
		move(func(i, n int) int { return 0 })
		return nil
	case "list.jump_bottom":
		move(func(i, n int) int { return n - 1 })
		return nil
	case "list.page_up":
		move(func(i, n int) int { return i - 10 })
		return nil
	case "list.page_down":
		move(func(i, n int) int { return i + 10 })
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
				m.commit(infoCell(m.st, fmt.Sprintf("Agent #%d (%s) %s.", a.Seq, sanitizeLine(a.Label), why)))
				return nil
			}
			m.wf.view = nil
			return m.selectThread(a.ThreadID)
		}
		return nil
	case "list.cancel":
		if v.runID != "" {
			// Back to the list, on the run that was open.
			v.cursor, v.runID, v.sel = v.runID, "", 0
			return nil
		}
		m.wf.view = nil
		return nil
	}
	if key == "ctrl+c" {
		m.wf.view = nil
	}
	return nil
}

// workflowLetter carries out one of the run keys (p r x R s S f). It
// reports whether key is one of them, applicable now or not.
func (m *model) workflowLetter(key string, run *wfRun, asked wfConfirm) bool {
	v := m.wf.view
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
	default:
		return false
	}
	return true
}
