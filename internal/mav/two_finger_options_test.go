package mav

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func runTwoFinger(t *testing.T, args ...string) (string, string) {
	t.Helper()
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.SimulatorUDID = "SIM-1"
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	runner := &sequenceRecordingRunner{tools: map[string]bool{"axe": true, "baguette": true, "xcrun": true}}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	_ = cli.Run(context.Background(), args)
	var input []string
	for _, command := range runner.commands {
		if strings.Contains(command, " gesture ") || strings.HasPrefix(command, "baguette pinch") || strings.HasPrefix(command, "baguette pan") {
			input = append(input, command)
		}
	}
	return out.String(), strings.Join(input, "\n")
}

func TestTwoFingerOptionsReachTheDriver(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"pinch pan", []string{"pinch", "--scale", "2", "--pan-x", "80", "--pan-y", "-40"}, "gesture two-finger-swipe -x 140 -y 400 --x2 260 --y2 400 --end-x 160 --end-y 360 --end-x2 400 --end-y2 360"},
		{"pinch angle", []string{"pinch", "--scale", "0.5", "--angle", "90"}, "gesture two-finger-swipe -x 200 -y 340 --x2 200 --y2 460 --end-x 200 --end-y 370 --end-x2 200 --end-y2 430"},
		{"pinch distance", []string{"pinch", "--scale", "2", "--distance", "100"}, "gesture pinch -x 200 -y 400 --radius 50 --scale 2"},
		{"rotate distance", []string{"rotate", "--degrees", "30", "--distance", "100"}, "gesture rotate -x 200 -y 400 --radius 50 --degrees 30"},
		{"pan distance and angle", []string{"twoFingerPan", "--pan-x", "10", "--distance", "100", "--angle", "90"}, "gesture two-finger-swipe -x 200 -y 350 --x2 200 --y2 450 --end-x 210 --end-y 350 --end-x2 210 --end-y2 450"},
		{"baguette pinch duration", []string{"--prefer-driver", "baguette", "pinch", "--scale", "2", "--duration", "1500ms"}, "--duration 1.5"},
		{"baguette pan duration", []string{"--prefer-driver", "baguette", "twoFingerPan", "--pan-x", "10", "--duration", "1500ms"}, "--duration 1.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"ui"}
			rest := tc.args
			if rest[0] == "--prefer-driver" {
				args, rest = []string{"--prefer-driver", rest[1], "ui"}, rest[2:]
			}
			args = append(append(args, rest...), "--x", "200", "--y", "400")
			out, input := runTwoFinger(t, args...)
			if !strings.Contains(input, tc.want) || !strings.Contains(out, "ok cmd=ui.") {
				t.Fatalf("output=%s input=%s", out, input)
			}
		})
	}
}

func TestTwoFingerOptionsNoDriverCanDoAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		option string
	}{
		{"pinch hold", []string{"ui", "pinch", "--scale", "2", "--hold", "2s"}, "--hold"},
		{"rotate hold", []string{"ui", "rotate", "--degrees", "30", "--hold", "2s"}, "--hold"},
		{"pan hold", []string{"ui", "twoFingerPan", "--pan-x", "10", "--hold", "2s"}, "--hold"},
		{"pinch rotate", []string{"ui", "pinch", "--scale", "2", "--rotate", "30"}, "--rotate"},
		{"pinch verify", []string{"ui", "pinch", "--scale", "2", "--verify"}, "--verify"},
		{"baguette pinch pan", []string{"--prefer-driver", "baguette", "ui", "pinch", "--scale", "2", "--pan-x", "80"}, "--pan-x"},
		{"baguette pan angle", []string{"--prefer-driver", "baguette", "ui", "twoFingerPan", "--pan-x", "80", "--angle", "90"}, "--angle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, input := runTwoFinger(t, append(tc.args, "--x", "200", "--y", "400")...)
			if !strings.Contains(out, "fail code=gesture_option_unsupported") || !strings.Contains(out, "option="+tc.option) || input != "" {
				t.Fatalf("output=%s input=%s", out, input)
			}
		})
	}
}
