package mav

import (
	"context"
	"errors"
	"image"
	_ "image/jpeg" // simulator screenshots may be JPEG
	_ "image/png"
	"os"
	"path/filepath"

	"github.com/bitomule/mav/internal/mav/drivers"
)

// axTreeStuckCode is the code a command fails with when the accessibility
// tree comes back empty while the screen is plainly showing something.
//
// After an XCUITest runner has driven a simulator, every app launched
// afterwards can expose an empty AXApplication to AXe and to idb until the
// simulator reboots. Without this, the symptom is a flow that fails with a bare
// wait_timeout, which looks like a wrong selector rather than a broken
// simulator.
const axTreeStuckCode = "ax_tree_stuck_empty"

// axTreeStuckError is what a wait returns instead of wait_timeout when the
// tree was empty over a visible screen. Error() is the code, so a flow step
// reports it as its code; fields() carries the explanation and the way out.
type axTreeStuckError struct {
	driver string
	udid   string
	probe  string
}

func (e *axTreeStuckError) Error() string { return axTreeStuckCode }

func (e *axTreeStuckError) fields() map[string]string {
	fields := map[string]string{
		"driver": e.driver,
		"reason": "simulator_accessibility_session_stuck",
		"screen": "visible",
		"cause":  "the accessibility tree is empty while the screen is not blank; this follows an XCUITest run on the simulator and AXe and idb stay empty for every app launched afterwards",
		"probe":  e.probe,
	}
	reboot := "xcrun simctl shutdown <udid> && xcrun simctl boot <udid>"
	if e.udid != "" {
		reboot = "xcrun simctl shutdown " + e.udid + " && xcrun simctl boot " + e.udid
		fields["udid"] = e.udid
	}
	fields["next"] = "reboot this simulator (" + reboot + ") and run again; `mav ui tree` does the reboot and relaunches the app. Coordinate taps and screenshots still work meanwhile"
	return fields
}

// axTreeStuckFields returns the explanation fields when err is (or wraps) an
// axTreeStuckError, and nil otherwise.
func axTreeStuckFields(err error) map[string]string {
	var stuck *axTreeStuckError
	if errors.As(err, &stuck) {
		return stuck.fields()
	}
	return nil
}

// mergeAXTreeStuckFields adds the stuck-tree explanation to fields when err
// is one, and returns fields either way.
func mergeAXTreeStuckFields(fields map[string]string, err error) map[string]string {
	extra := axTreeStuckFields(err)
	if extra == nil {
		return fields
	}
	if fields == nil {
		fields = map[string]string{}
	}
	for key, value := range extra {
		fields[key] = value
	}
	return fields
}

// diagnoseStuckAXTree reads the screen once, fresh, and reports whether it is
// the stuck state: a simulator whose accessibility tree is empty although the
// screenshot shows content. It returns nil in every other case, including when
// anything it needs cannot be read, so a caller can fall back to its own
// error. Only simulators are diagnosed; a device has no such state to report.
func (c CLI) diagnoseStuckAXTree(ctx context.Context, cfg Config) *axTreeStuckError {
	if targetKind(cfg) != drivers.KindSim {
		return nil
	}
	described, err := c.describeUITreeUncached(ctx, cfg, "auto", false)
	if err != nil || described.Result.Err != nil || !isEmptyAXTree(described.Result.Stdout) {
		return nil
	}
	return c.confirmStuckAXTree(ctx, cfg, described.Driver)
}

// confirmStuckAXTree is the second half of the diagnosis, for a caller that
// already holds an empty tree: it checks that the screen is not blank, which
// is what separates a stuck simulator from an app that really shows nothing
// yet (a splash, a launch in progress).
func (c CLI) confirmStuckAXTree(ctx context.Context, cfg Config, driver string) *axTreeStuckError {
	if targetKind(cfg) != drivers.KindSim {
		return nil
	}
	if probe := c.screenHasContent(ctx, cfg); probe != "" {
		return &axTreeStuckError{driver: driver, udid: cfg.SimulatorUDID, probe: probe}
	}
	return nil
}

// screenHasContent names the evidence that the screen is showing something:
// "screenshot" when a fresh screenshot is not a single flat colour, or
// "system_tree" when baguette, which does not depend on the app's
// accessibility session, still lists elements. Empty when neither shows
// content or neither could be read.
func (c CLI) screenHasContent(ctx context.Context, cfg Config) string {
	dir, err := os.MkdirTemp("", "mav-ax-probe-")
	if err == nil {
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "probe.png")
		if result, shotErr := c.captureScreenshot(ctx, cfg, path); shotErr == nil && result.Err == nil && imageFileHasContent(path) {
			return "screenshot"
		}
	}
	if raw, err := baguetteTree(ctx, c.router(), targetFromConfig(cfg), false); err == nil && len(ExtractElements(raw)) > 1 {
		return "system_tree"
	}
	return ""
}

// imageFileHasContent reports whether the image at path has more than one
// colour, sampled on a grid. An unreadable file counts as no content: the
// diagnosis must never be claimed on evidence it could not read.
func imageFileHasContent(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	img, _, err := image.Decode(file)
	if err != nil {
		return false
	}
	return imageHasContent(img)
}

func imageHasContent(img image.Image) bool {
	bounds := img.Bounds()
	if bounds.Dx() == 0 || bounds.Dy() == 0 {
		return false
	}
	const steps = 24
	var first [4]uint32
	for iy := 0; iy < steps; iy++ {
		for ix := 0; ix < steps; ix++ {
			x := bounds.Min.X + ix*(bounds.Dx()-1)/(steps-1)
			y := bounds.Min.Y + iy*(bounds.Dy()-1)/(steps-1)
			r, g, b, a := img.At(x, y).RGBA()
			if ix == 0 && iy == 0 {
				first = [4]uint32{r, g, b, a}
				continue
			}
			if [4]uint32{r, g, b, a} != first {
				return true
			}
		}
	}
	return false
}

// stuckWaitError is what a timed-out wait returns: the stuck-tree error when
// the tree is stuck, the plain wait_timeout otherwise.
func (c CLI) stuckWaitError(ctx context.Context) error {
	if cfg, err := c.mustLoadConfig(); err == nil {
		if stuck := c.diagnoseStuckAXTree(ctx, cfg); stuck != nil {
			return stuck
		}
	}
	return errors.New("wait_timeout")
}
