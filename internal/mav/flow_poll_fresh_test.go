package mav

import "testing"

// Polling steps must read a fresh tree on every poll.
//
// Inside `mav run` the tree cache is armed, and a step only dirties it on the
// way into and out of itself. A wait/waitUntil polls many times INSIDE one
// step, so without this the first poll stored a tree and every later poll was
// handed that same tree until the timeout, even though the screen had changed.

const pollBeforeTree = `[{"AXUniqueId":"results","AXLabel":"Searching","type":"Group","enabled":true,"AXFrame":"{{0, 0}, {390, 844}}"}]`

const pollAfterTree = `[{"AXUniqueId":"results","AXLabel":"Searching","type":"Group","enabled":true,"AXFrame":"{{0, 0}, {390, 844}}"},{"AXLabel":"No results found for xyz","type":"StaticText","enabled":true,"AXFrame":"{{0, 100}, {390, 40}}"}]`

func pollFreshCLI(t *testing.T, trees ...string) (CLI, *sequenceRecordingRunner) {
	t.Helper()
	cli, runner, _ := findActionCLI(t)
	runner.seq["axe --output json describe-ui --udid "+findActionUDID] = trees
	return cli, runner
}

func TestWaitUntilSeesAChangeThatArrivesAfterTheFirstPoll(t *testing.T) {
	cli, runner := pollFreshCLI(t, pollBeforeTree, pollAfterTree)
	err := cli.waitForConditionSet(t.Context(), map[string]string{"timeout": "5s"},
		[]FlowCondition{{TextStartsWith: "No results found for"}}, nil, nil, "auto")
	if err != nil {
		t.Fatalf("waitUntil kept polling a cached tree: %v", err)
	}
	// The app tree only: the first poll, which missed, also looks in the
	// system tree (baguette's describe-ui), and that read is not a poll.
	if n := countCalls(runner.commands, "axe --output json describe-ui"); n != 2 {
		t.Fatalf("describe-ui calls=%d, want 2 (one per poll)", n)
	}
}

func TestWaitAfterAFailedPollReadsAgain(t *testing.T) {
	cli, _ := pollFreshCLI(t, pollBeforeTree, pollAfterTree)
	err := cli.waitForConditionSet(t.Context(), map[string]string{"timeout": "5s", "text": "No results found for xyz"},
		nil, nil, nil, "auto")
	if err != nil {
		t.Fatalf("wait kept polling a cached tree: %v", err)
	}
}

// A passing assert must still be served from the cache: it is a read-only step
// and re-reading on its first poll would cost 320 ms for nothing.
func TestAFirstPollStillUsesTheCachedTree(t *testing.T) {
	cli, runner := pollFreshCLI(t, pollAfterTree)
	cli.trees.store("auto", false, describedUITree{Driver: "axe", Result: CommandResult{Stdout: pollAfterTree}})
	err := cli.waitForConditionSet(t.Context(), map[string]string{"timeout": "1s", "text": "No results found for xyz"},
		nil, nil, nil, "auto")
	if err != nil {
		t.Fatal(err)
	}
	if n := countCalls(runner.commands, "describe-ui"); n != 0 {
		t.Fatalf("describe-ui calls=%d, want 0: the first poll should reuse the cached tree", n)
	}
}

func TestStableConditionComparesTwoRealReads(t *testing.T) {
	// Two reads of one cache entry are equal by construction, which made every
	// screen "stable" - including one that was still drawing.
	cli, _ := pollFreshCLI(t, pollBeforeTree, pollAfterTree)
	ok, err := cli.evaluateSingleConditionWithPrefer(t.Context(), FlowCondition{Stable: true}, "auto")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("a screen that changed between two reads was declared stable")
	}
}

func TestScrollUntilReadsAFreshTreeAfterEachSwipe(t *testing.T) {
	cli, _ := pollFreshCLI(t, pollBeforeTree, pollAfterTree)
	fields, err := cli.scrollUntilFlowConditionWithSelector(t.Context(),
		map[string]string{"maxSwipes": "2"}, Selector{TextStartsWith: "No results found for"}, "auto")
	if err != nil {
		t.Fatalf("scrollUntil never saw the screen after its swipe: %v %v", err, fields)
	}
}
