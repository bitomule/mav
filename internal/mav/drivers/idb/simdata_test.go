package idb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bitomule/mav/internal/mav/drivers"
)

func TestIDBSimulatorDataCommands(t *testing.T) {
	payload := filepath.Join(t.TempDir(), "push.json")
	if err := os.WriteFile(payload, []byte(`{"aps":{"alert":"hi"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	exec := &fakeExec{tools: map[string]bool{"idb": true}}
	d := New(exec)
	target := drivers.Target{Kind: drivers.KindSim, UDID: "SIM-1"}
	ctx := context.Background()
	steps := []func() error{
		func() error {
			return d.SetPermission(ctx, target, "com.example.app", drivers.PermissionGrant, []string{"notification", "camera"})
		},
		func() error {
			return d.SetPermission(ctx, target, "com.example.app", drivers.PermissionReset, []string{"notification"})
		},
		func() error { return d.ResetKeychain(ctx, target) },
		func() error { return d.AddMedia(ctx, target, []string{"/tmp/a.jpg"}) },
		func() error { return d.Push(ctx, target, "com.example.app", payload) },
		func() error { return d.SimulateMemoryWarning(ctx, target) },
	}
	for i, step := range steps {
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	want := []string{
		"idb approve com.example.app notification camera --udid SIM-1",
		"idb revoke com.example.app notification --udid SIM-1",
		"idb clear-keychain --udid SIM-1",
		"idb add-media /tmp/a.jpg --udid SIM-1",
		`idb notification send com.example.app {"aps":{"alert":"hi"}} --udid SIM-1`,
		"idb simulate-memory-warning --udid SIM-1",
	}
	if strings.Join(exec.commands, "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s\nwant:\n%s", strings.Join(exec.commands, "\n"), strings.Join(want, "\n"))
	}
}

// `idb revoke` returns a permission to undecided; it stores no refusal. A
// denial is refused before anything runs, not approximated by a revoke that
// would leave the app prompting.
func TestIDBRefusesAPermissionDenial(t *testing.T) {
	exec := &fakeExec{tools: map[string]bool{"idb": true}}
	err := New(exec).SetPermission(context.Background(), drivers.Target{Kind: drivers.KindSim, UDID: "SIM-1"}, "com.example.app", drivers.PermissionRevoke, []string{"notification"})
	if err == nil || len(exec.commands) != 0 {
		t.Fatalf("err=%v commands=%v", err, exec.commands)
	}
}

func TestIDBSimulatorDataCapabilitiesAreSimulatorOnly(t *testing.T) {
	d := New(&fakeExec{})
	sim := d.Provides(drivers.Target{Kind: drivers.KindSim})
	device := d.Provides(drivers.Target{Kind: drivers.KindDevice})
	for _, c := range simulatorDataCapabilities {
		if !sim.Has(c) || device.Has(c) {
			t.Fatalf("%s: sim=%v device=%v", c, sim.Has(c), device.Has(c))
		}
	}
	// Behind simctl wherever simctl also serves the capability.
	for _, c := range []drivers.Capability{drivers.CapKeychainReset, drivers.CapMediaAdd, drivers.CapPush} {
		if cost := d.Cost(c, drivers.Target{Kind: drivers.KindSim}); cost == 0 {
			t.Fatalf("%s: idb must not tie with simctl", c)
		}
	}
}
