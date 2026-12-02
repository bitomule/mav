package mav

import (
	"context"
	"fmt"
	"strings"

	"github.com/bitomule/mav/internal/mav/drivers"
	"github.com/bitomule/mav/internal/mav/drivers/axe"
	"github.com/bitomule/mav/internal/mav/drivers/baguette"
	"github.com/bitomule/mav/internal/mav/drivers/idb"
)

// setupCoreDeps is what `mav setup --install deps` installs: every simulator
// driver mav routes to. AXe 2 goes first because it is the one every UI
// command needs; baguette and idb serve what AXe 2 and simctl do not (the
// system tree and input healing, and the permissions and memory warnings only
// idb can reach). A machine set up with mav used to have AXe alone, and an
// idb_companion from years earlier sat refused by the floor with nothing
// lifting it.
var setupCoreDeps = []string{"axe", "baguette", "idb"}

// setupFloor is how setup proves a tool it just installed is one mav drives,
// and how it lifts one that is not.
//
// The proof is the driver's own Probe, the same check every command runs, so
// setup cannot call a tool fine that the next command then refuses. The lift
// is an explicit `brew upgrade`: `brew install` does upgrade an outdated
// formula, but not with HOMEBREW_NO_INSTALL_UPGRADE set, and an install that
// reports success while leaving the old version in place is exactly how a
// 2022 companion survived a rerun.
type setupFloor struct {
	floor   string
	upgrade []string
	probe   func(context.Context, drivers.Executor) drivers.HealthReport
}

var setupFloors = map[string]setupFloor{
	"axe": {
		floor:   axe.MinimumVersion,
		upgrade: []string{"brew", "upgrade", "cameroncooke/axe/axe"},
		probe: func(ctx context.Context, exec drivers.Executor) drivers.HealthReport {
			return axe.New(exec).Probe(ctx, exec)
		},
	},
	"baguette": {
		floor:   baguette.MinVersion,
		upgrade: []string{"brew", "upgrade", "tddworks/tap/baguette"},
		probe: func(ctx context.Context, exec drivers.Executor) drivers.HealthReport {
			return baguette.New(exec).Probe(ctx, exec)
		},
	},
	"idb": {
		floor:   idb.MinCompanionVersion,
		upgrade: []string{"brew", "upgrade", "facebook/fb/idb-companion"},
		probe: func(ctx context.Context, exec drivers.Executor) drivers.HealthReport {
			return idb.New(exec).Probe(ctx, exec)
		},
	},
}

// ensureSetupFloor checks tool against its floor after it was installed, and
// upgrades it once when it is below. It reports whether setup may go on; when
// it may not, the failure has already been written. upgraded is true when the
// upgrade was needed and worked, so the caller can say so.
func (c CLI) ensureSetupFloor(ctx context.Context, opts GlobalOptions, tool string) (ok bool, upgraded bool, err error) {
	floor, known := setupFloors[tool]
	if !known {
		return true, false, nil
	}
	exec := NewExecutor(c.Runner)
	report := floor.probe(ctx, exec)
	if report.IsHealthy() {
		return true, false, nil
	}
	if report.State == drivers.HealthMissing {
		return false, false, Fail("setup_failed", map[string]string{
			"tool":   tool,
			"stderr": "installed, but " + firstNonEmpty(report.Detail, tool+" is not on PATH"),
			"next":   "put Homebrew's bin directory on PATH, then rerun mav setup --install " + tool,
		}).Write(c.Stdout)
	}
	if opts.Verbose {
		fmt.Fprintln(c.Stderr, strings.Join(floor.upgrade, " "))
	}
	if result := c.Runner.Run(ctx, floor.upgrade[0], floor.upgrade[1:]...); result.Err != nil {
		return false, false, Fail("setup_failed", map[string]string{
			"tool":   tool,
			"floor":  floor.floor,
			"detail": report.Detail,
			"stderr": firstLine(result.Stderr),
			"next":   "brew update && " + strings.Join(floor.upgrade, " "),
		}).Write(c.Stdout)
	}
	after := floor.probe(ctx, exec)
	if after.IsHealthy() {
		return true, true, nil
	}
	return false, false, Fail("setup_failed", map[string]string{
		"tool":   tool,
		"floor":  floor.floor,
		"stderr": after.Detail,
		"next":   firstNonEmpty(after.Next, "brew update && "+strings.Join(floor.upgrade, " ")),
	}).Write(c.Stdout)
}

// requireIDBClientInstaller refuses to install idb when there is no way to put
// its client on the machine. The companion alone is not idb: without pipx the
// client step used to be skipped in silence, setup said ok, and every command
// that needed idb then found no `idb` on PATH. An idb client that is already
// installed is enough to go on with the companion.
func (c CLI) requireIDBClientInstaller() (bool, error) {
	if _, err := c.Runner.LookPath("pipx"); err == nil {
		return true, nil
	}
	if _, err := c.Runner.LookPath("idb"); err == nil {
		return true, nil
	}
	return false, Fail("setup_failed", map[string]string{
		"tool":   "idb",
		"stderr": "pipx is missing, so the idb client (fb-idb) cannot be installed",
		"next":   "brew install pipx python@3.12, then rerun mav setup --install idb",
	}).Write(c.Stdout)
}
