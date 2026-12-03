package idb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/bitomule/mav/internal/mav/drivers"
)

// simulatorDataCapabilities are what idb serves on a simulator beyond its
// usual set. Notifications, camera and the memory warning are idb's alone;
// the rest are a fallback behind simctl, which is cheaper and ships with
// Xcode.
var simulatorDataCapabilities = []drivers.Capability{
	drivers.CapNotificationPermission,
	drivers.CapCameraPermission,
	drivers.CapMemoryWarning,
	drivers.CapKeychainReset,
	drivers.CapMediaAdd,
	drivers.CapPush,
}

// SetPermission approves, or returns to undecided, in one call. `idb revoke`
// does not store a refusal: measured on an iOS 26.4 simulator, a revoked
// notification or camera permission reads notDetermined and the app prompts
// again. So revoke is what a reset is, and a denial is refused rather than
// reported as applied.
func (d *Driver) SetPermission(ctx context.Context, target drivers.Target, bundleID string, action drivers.PermissionAction, services []string) error {
	if bundleID == "" {
		return errors.New("idb: permissions need a bundle id")
	}
	if len(services) == 0 {
		return nil
	}
	var verb string
	switch action {
	case drivers.PermissionGrant:
		verb = "approve"
	case drivers.PermissionReset:
		verb = "revoke"
	default:
		return fmt.Errorf("idb: cannot %s %s; it approves, or returns a permission to undecided (revoke), and stores no refusal", action, strings.Join(services, ","))
	}
	args := append([]string{verb, bundleID}, services...)
	res := d.exec.Run(ctx, "idb", targetArgs(target, args...)...)
	if res.Err != nil {
		return fmt.Errorf("idb %s %s: %s", verb, strings.Join(services, ","), firstLine(res.Stderr))
	}
	return nil
}

func (d *Driver) ResetKeychain(ctx context.Context, target drivers.Target) error {
	res := d.exec.Run(ctx, "idb", targetArgs(target, "clear-keychain")...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}

func (d *Driver) AddMedia(ctx context.Context, target drivers.Target, paths []string) error {
	if len(paths) == 0 {
		return errors.New("idb: add-media needs at least one file")
	}
	res := d.exec.Run(ctx, "idb", targetArgs(target, append([]string{"add-media"}, paths...)...)...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}

// Push sends the payload's contents: `idb notification send` takes the JSON
// itself, not a path to it.
func (d *Driver) Push(ctx context.Context, target drivers.Target, bundleID string, payloadPath string) error {
	if bundleID == "" {
		return errors.New("idb: push needs a bundle id")
	}
	payload, err := os.ReadFile(payloadPath)
	if err != nil {
		return fmt.Errorf("idb: read push payload: %w", err)
	}
	res := d.exec.Run(ctx, "idb", targetArgs(target, "notification", "send", bundleID, string(payload))...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}

func (d *Driver) SimulateMemoryWarning(ctx context.Context, target drivers.Target) error {
	res := d.exec.Run(ctx, "idb", targetArgs(target, "simulate-memory-warning")...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}
