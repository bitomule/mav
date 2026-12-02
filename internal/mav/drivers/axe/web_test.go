package axe

import (
	"strings"
	"testing"

	"github.com/bitomule/mav/internal/mav/drivers"
)

func TestWebReferenceSnapshotAsksForWebContentOnTheFirstPageOnly(t *testing.T) {
	f := fake()
	n := 0
	f.handle = func(_ string, args []string) drivers.ExecResult {
		n++
		capture := `{"cache":{"status":"refreshed","requiresRefresh":false},"capture":{"snapshotID":"s1","applicationPID":101,"context":{"bootIdentity":"boot","screenID":1},"targets":["e1|tap|button|Sign in||sign-in","w1|typeText|text-field|Username|Username|"],"scroll":[],"webContent":{"controls":2},"nextRowOffset":64}}`
		if n == 2 {
			capture = `{"cache":{"status":"refreshed","requiresRefresh":false},"capture":{"snapshotID":"s1","applicationPID":101,"context":{"bootIdentity":"boot","screenID":1},"targets":["w2|tap|button|Log in||"],"scroll":[]}}`
		}
		return drivers.ExecResult{Stdout: agentOutput(false, capture, "")}
	}
	s, err := New(f).WebReferenceSnapshot(t.Context(), drivers.Target{Kind: drivers.KindSim, UDID: "SIM-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.commands[0], "describe-ui --row-limit 64 --web --agent --view full") || strings.Contains(f.commands[1], "--web") {
		t.Fatalf("--web belongs to the capture, not to its later pages: %v", f.commands)
	}
	if s.WebControls != 2 || len(s.Elements) != 3 || s.Elements[2].Ref != "w2" {
		t.Fatalf("%+v", s)
	}
}

func TestReferenceSnapshotDoesNotAskForWebContent(t *testing.T) {
	f := fake()
	f.handle = func(_ string, args []string) drivers.ExecResult {
		return drivers.ExecResult{Stdout: agentOutput(false, agentCapture("s1", ""), "")}
	}
	if _, err := New(f).ReferenceSnapshot(t.Context(), drivers.Target{Kind: drivers.KindSim, UDID: "SIM-1"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(f.commands, "\n"), "--web") {
		t.Fatalf("the goal engine's snapshot changed: %v", f.commands)
	}
}

func TestWebReferenceSnapshotRefusesAnAXeWithoutWebSupport(t *testing.T) {
	f := fake()
	d := New(f)
	d.health = drivers.HealthReport{State: drivers.HealthOK, Tools: map[string]string{"axe.version": "2.0.4"}}
	_, err := d.WebReferenceSnapshot(t.Context(), drivers.Target{Kind: drivers.KindSim, UDID: "SIM-1"})
	if err == nil || !strings.Contains(err.Error(), "2.1.0") || len(f.commands) != 0 {
		t.Fatalf("AXe 2.0.4 has no --web; err=%v commands=%v", err, f.commands)
	}
}

func TestWebSupportedVersions(t *testing.T) {
	for version, want := range map[string]bool{"": false, "2.0.4": false, "2.1.0": true, "2.2.0": true, "3.0.0-rc1": true} {
		if got := WebSupported(version); got != want {
			t.Fatalf("WebSupported(%q)=%v", version, got)
		}
	}
	for ref, want := range map[string]bool{"w1": true, "w12": true, "e3": false, "w": false, "wx": false} {
		if got := drivers.IsWebReference(ref); got != want {
			t.Fatalf("IsWebReference(%q)=%v", ref, got)
		}
	}
}
