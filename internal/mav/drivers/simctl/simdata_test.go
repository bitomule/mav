package simctl

import (
	"context"
	"strings"
	"testing"

	"github.com/bitomule/mav/internal/mav/drivers"
)

type recordingExec struct {
	fakeExec
	calls []string
}

func (r *recordingExec) Run(_ context.Context, name string, args ...string) drivers.ExecResult {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	return drivers.ExecResult{}
}

func TestSimulatorDataCommands(t *testing.T) {
	target := drivers.Target{Kind: drivers.KindSim, UDID: "SIM-1"}
	exec := &recordingExec{}
	d := New(exec)
	ctx := context.Background()
	if err := d.SetPermission(ctx, target, "com.example.app", drivers.PermissionGrant, []string{"photos", "location-always"}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetPermission(ctx, target, "com.example.app", drivers.PermissionReset, []string{"microphone"}); err != nil {
		t.Fatal(err)
	}
	if err := d.ResetKeychain(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := d.AddMedia(ctx, target, []string{"/tmp/a.jpg", "/tmp/b.mov"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Push(ctx, target, "com.example.app", "/tmp/push.json"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"xcrun simctl privacy SIM-1 grant photos com.example.app",
		"xcrun simctl privacy SIM-1 grant location-always com.example.app",
		"xcrun simctl privacy SIM-1 reset microphone com.example.app",
		"xcrun simctl keychain SIM-1 reset",
		"xcrun simctl addmedia SIM-1 /tmp/a.jpg /tmp/b.mov",
		"xcrun simctl push SIM-1 com.example.app /tmp/push.json",
	}
	if strings.Join(exec.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(exec.calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestSimulatorDataCapabilitiesAreSimulatorOnlyAndCanonical(t *testing.T) {
	d := New(&fakeExec{})
	caps := []drivers.Capability{drivers.CapPermissions, drivers.CapKeychainReset, drivers.CapMediaAdd, drivers.CapPush}
	sim := d.Provides(drivers.Target{Kind: drivers.KindSim})
	device := d.Provides(drivers.Target{Kind: drivers.KindDevice})
	for _, c := range caps {
		if !sim.Has(c) || device.Has(c) {
			t.Fatalf("%s: sim=%v device=%v", c, sim.Has(c), device.Has(c))
		}
		if cost := d.Cost(c, drivers.Target{Kind: drivers.KindSim}); cost != 0 {
			t.Fatalf("%s cost=%d", c, cost)
		}
	}
	if sim.Has(drivers.CapNotificationPermission) || sim.Has(drivers.CapMemoryWarning) {
		t.Fatal("simctl cannot grant notifications or simulate a memory warning")
	}
}
