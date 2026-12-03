package mav

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// emptyAXTree is what AXe returns for an app launched after an XCUITest run:
// an AXApplication with no children and a zero frame.
const emptyAXTree = `[{"type":"Application","role":"AXApplication","AXFrame":"{{0, 0}, {0, 0}}","children":[]}]`

// shotRunner answers `axe screenshot --output PATH` by writing a PNG, flat or
// with a stripe, so the diagnosis can tell a blank screen from a visible one.
type shotRunner struct {
	fakeRunner
	flat bool
}

func (r shotRunner) Run(ctx context.Context, name string, args ...string) CommandResult {
	if filepath.Base(name) == "axe" && len(args) > 2 && args[2] == "screenshot" {
		for i := 3; i < len(args)-1; i++ {
			if args[i] == "--output" {
				writeStuckTestPNG(args[i+1], r.flat)
			}
		}
	}
	return r.fakeRunner.Run(ctx, name, args...)
}

func writeStuckTestPNG(path string, flat bool) {
	img := image.NewRGBA(image.Rect(0, 0, 60, 120))
	for y := 0; y < 120; y++ {
		for x := 0; x < 60; x++ {
			c := color.RGBA{255, 255, 255, 255}
			if !flat && y > 40 && y < 80 {
				c = color.RGBA{0, 0, 0, 255}
			}
			img.Set(x, y, c)
		}
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	f, err := os.Create(path)
	if err != nil {
		return
	}
	defer f.Close()
	_ = png.Encode(f, img)
}

func stuckTestCLI(t *testing.T, tree string, flat bool, out *bytes.Buffer) CLI {
	t.Helper()
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.Tools = map[string]bool{"axe": true}
	cfg.SimulatorUDID = "TEST-UDID"
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	runner := shotRunner{fakeRunner: fakeRunner{tools: cfg.Tools, out: map[string]string{"axe --output json describe-ui --udid TEST-UDID": tree}}, flat: flat}
	return CLI{Runner: runner, Root: root, Stdout: out, Stderr: &bytes.Buffer{}}
}

func TestUIWaitNamesStuckAXTreeWhenScreenIsVisible(t *testing.T) {
	var out bytes.Buffer
	cli := stuckTestCLI(t, emptyAXTree, false, &out)
	allowFail(t, cli.Run(context.Background(), []string{"ui", "wait", "--id", "search", "--timeout", "1ms"}))
	got := out.String()
	for _, want := range []string{"fail code=ax_tree_stuck_empty", "probe=screenshot", "xcrun simctl shutdown TEST-UDID && xcrun simctl boot TEST-UDID", "udid=TEST-UDID"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, "ui_wait_timeout") {
		t.Fatalf("a stuck tree must not read as a plain timeout: %q", got)
	}
}

func TestUIWaitKeepsPlainTimeoutWhenScreenIsBlank(t *testing.T) {
	var out bytes.Buffer
	cli := stuckTestCLI(t, emptyAXTree, true, &out)
	allowFail(t, cli.Run(context.Background(), []string{"ui", "wait", "--id", "search", "--timeout", "1ms"}))
	if got := out.String(); !strings.Contains(got, "fail code=ui_wait_timeout") || strings.Contains(got, "ax_tree_stuck_empty") {
		t.Fatalf("a blank screen is not the stuck state: %q", got)
	}
}

func TestUIWaitKeepsPlainTimeoutWhenTreeHasContent(t *testing.T) {
	var out bytes.Buffer
	cli := stuckTestCLI(t, `[{"AXLabel":"Other","role":"Button"}]`, false, &out)
	allowFail(t, cli.Run(context.Background(), []string{"ui", "wait", "--id", "search", "--timeout", "1ms"}))
	if got := out.String(); !strings.Contains(got, "fail code=ui_wait_timeout") || strings.Contains(got, "ax_tree_stuck_empty") {
		t.Fatalf("a populated tree that lacks the id is a plain timeout: %q", got)
	}
}

func TestFlowWaitStepReportsStuckAXTree(t *testing.T) {
	var out bytes.Buffer
	cli := stuckTestCLI(t, emptyAXTree, false, &out)
	step := FlowStep{Action: "wait", Params: map[string]string{"id": "search", "timeout": "1ms"}}
	run, err := NewProjectRunState(cli.Root)
	if err != nil {
		t.Fatal(err)
	}
	fields, stepErr := cli.executeFlowStep(context.Background(), run, 0, step)
	if stepErr == nil || stepErr.Error() != "ax_tree_stuck_empty" {
		t.Fatalf("step error = %v, want ax_tree_stuck_empty", stepErr)
	}
	if !strings.Contains(fields["next"], "xcrun simctl shutdown TEST-UDID") || fields["id"] != "search" {
		t.Fatalf("fields = %v", fields)
	}
}

func TestUITreeNamesStuckAXTree(t *testing.T) {
	var out bytes.Buffer
	cli := stuckTestCLI(t, emptyAXTree, false, &out)
	allowFail(t, cli.Run(context.Background(), []string{"ui", "tree"}))
	if got := out.String(); !strings.Contains(got, "fail code=ax_tree_stuck_empty") {
		t.Fatalf("got %q", got)
	}
}

func TestImageHasContent(t *testing.T) {
	dir := t.TempDir()
	flat, striped := filepath.Join(dir, "flat.png"), filepath.Join(dir, "striped.png")
	writeStuckTestPNG(flat, true)
	writeStuckTestPNG(striped, false)
	if imageFileHasContent(flat) {
		t.Fatal("a flat image has no content")
	}
	if !imageFileHasContent(striped) {
		t.Fatal("a striped image has content")
	}
	if imageFileHasContent(filepath.Join(dir, "missing.png")) {
		t.Fatal("an unreadable image must not count as content")
	}
}
