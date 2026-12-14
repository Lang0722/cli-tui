package workflow

import (
	"sort"
	"sync"
	"time"
)

// Batch is what changed in one run since the previous batch.
type Batch struct {
	Run RunState
	// Agents are the rows that changed, by Seq, each in its latest state.
	Agents []AgentState
	// Reset says the run started a new execution (a resume or a restart):
	// the agent list starts over with Agents.
	Reset bool
	// Transition says the run's status changed (it started, was paused,
	// ended, …): a line for the conversation. A batch with a transition
	// is delivered at once, and so is one whose Run.Halting changed.
	Transition bool
	Logs       []string
	Warnings   []string
}

// Batcher turns the engine's events into a few batches a second per run,
// for a harness that forwards progress over a wire: a run with hundreds
// of agents would otherwise send thousands of events. Use its Event
// method as Config.OnEvent.
//
// Status changes and warnings are delivered at once, agent rows and log
// lines after at most the interval. Batches of one run arrive in order,
// from one goroutine at a time.
type Batcher struct {
	interval time.Duration
	sink     func(Batch)

	mu      sync.Mutex
	pending map[string]*pendingBatch
	status  map[string]runMark // last delivered status per run
	timer   *time.Timer
	sinkMu  sync.Mutex // one delivery at a time
}

type runMark struct {
	status  Status
	halting Status
	exec    int
}

type pendingBatch struct {
	b      Batch
	agents map[int]AgentState
	urgent bool // deliver at once
}

// NewBatcher returns a Batcher that calls sink. An interval of 0 means
// 100ms.
func NewBatcher(interval time.Duration, sink func(Batch)) *Batcher {
	if interval <= 0 {
		interval = 100 * time.Millisecond
	}
	return &Batcher{interval: interval, sink: sink, pending: map[string]*pendingBatch{}, status: map[string]runMark{}}
}

// Event takes one engine event.
func (b *Batcher) Event(ev Event) {
	b.mu.Lock()
	p := b.pending[ev.Run.ID]
	if p == nil {
		p = &pendingBatch{agents: map[int]AgentState{}}
		b.pending[ev.Run.ID] = p
	}
	p.b.Run = ev.Run
	last, known := b.status[ev.Run.ID]
	if !known || last.status != ev.Run.Status || last.exec != ev.Run.Execution {
		p.b.Transition = true
	}
	if known && last.halting != ev.Run.Halting {
		p.urgent = true
	}
	if ((known && last.exec != ev.Run.Execution) || (!known && ev.Run.Execution > 1)) && !p.b.Reset {
		// A new execution (also of a run from before this Batcher
		// existed): rows of the old one are gone.
		p.b.Reset = true
		p.agents = map[int]AgentState{}
	}
	b.status[ev.Run.ID] = runMark{ev.Run.Status, ev.Run.Halting, ev.Run.Execution}
	switch ev.Kind {
	case EventAgent:
		if ev.Agent != nil {
			p.agents[ev.Agent.Seq] = *ev.Agent
		}
	case EventLog:
		p.b.Logs = append(p.b.Logs, ev.Message)
	case EventWarning:
		p.b.Warnings = append(p.b.Warnings, ev.Message)
	}
	now := p.b.Transition || p.urgent || len(p.b.Warnings) > 0
	if !now && b.timer == nil {
		b.timer = time.AfterFunc(b.interval, b.Flush)
	}
	b.mu.Unlock()
	if now {
		b.Flush()
	}
}

// Flush delivers everything that is pending.
func (b *Batcher) Flush() {
	b.sinkMu.Lock()
	defer b.sinkMu.Unlock()
	b.mu.Lock()
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	pending := b.pending
	b.pending = map[string]*pendingBatch{}
	b.mu.Unlock()
	ids := make([]string, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := pending[id]
		for _, a := range p.agents {
			p.b.Agents = append(p.b.Agents, a)
		}
		sort.Slice(p.b.Agents, func(i, j int) bool { return p.b.Agents[i].Seq < p.b.Agents[j].Seq })
		b.sink(p.b)
	}
}

// Forget drops what the Batcher remembers of a run that is gone.
func (b *Batcher) Forget(runID string) {
	b.mu.Lock()
	delete(b.status, runID)
	delete(b.pending, runID)
	b.mu.Unlock()
}
