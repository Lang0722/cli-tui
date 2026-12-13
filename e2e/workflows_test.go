package e2e

import "testing"

// A workflow run in the real app: started by the agent, watched in
// /workflows, paused and resumed (finished agents are reused), saved, and
// run again from its slash command.
func TestWorkflows(t *testing.T) {
	t.Parallel()
	s := start(t, opts{})
	s.submit("run a large workflow over many items")
	s.waitFor("• Started workflow survey-items")
	s.waitIdle()
	s.waitScreen("workflow survey-items running · ")
	s.waitScreen(" agents · /workflows to view")

	s.submit("/workflows")
	s.waitScreen("› ● survey-items  running")
	s.keys("Enter")
	s.waitScreen("Workflow survey-items  ● running")
	s.waitScreen("● Survey")
	s.waitScreen("queued  Survey")
	s.keys("p")
	s.waitScreen("Workflow survey-items  ‖ paused")
	s.waitScreen("interrupted  Survey")
	s.waitScreen("r resume · x stop")
	s.keys("r")
	s.waitScreen("● running · start 2")
	s.waitScreen("reused  List")
	s.keys("s")
	s.keys("Escape")
	s.waitScreen("Saved  run one with its slash command")
	s.waitScreen("/survey-items  user  Survey a long list of items")
	s.keys("Escape")
	s.waitGone("Scripts that fan work out over many agents")

	s.waitFor("• Paused workflow survey-items")
	s.waitFor("• Resumed workflow survey-items")
	s.waitFor("Saved the workflow as /survey-items")
	s.waitFor("• Workflow survey-items completed")
	s.waitFor("The survey-items workflow finished: 41 agents (")
	s.waitIdle()
	s.waitGone("workflow survey-items running")
	if n := s.count("• Started workflow survey-items"); n != 1 {
		t.Errorf("the start printed %d times", n)
	}

	// The saved workflow is a slash command now.
	s.submit("/survey-items")
	s.poll("the second run to start", func() bool { return s.count("• Started workflow survey-items") == 2 })
	s.submit("/workflows")
	s.waitScreen("survey-items  running")
	s.keys("x")
	s.keys("Escape")
	s.waitFor("• Stopped workflow survey-items")
}
