package simctl

import (
	"context"
	"errors"
	"fmt"

	"github.com/bitomule/mav/internal/mav/drivers"
)

// SetPermission runs one `simctl privacy` per service: simctl takes a single
// service per call. It stops at the first failure and names the service, so a
// half-applied set is never reported as applied.
func (d *Driver) SetPermission(ctx context.Context, target drivers.Target, bundleID string, action drivers.PermissionAction, services []string) error {
	if bundleID == "" {
		return errors.New("simctl: privacy needs a bundle id")
	}
	for _, service := range services {
		res := d.exec.Run(ctx, "xcrun", "simctl", "privacy", simUDID(target), string(action), service, bundleID)
		if res.Err != nil {
			return fmt.Errorf("simctl privacy %s %s: %s", action, service, firstLine(res.Stderr))
		}
	}
	return nil
}

// ResetKeychain empties the simulator keychain. It is simulator-wide: simctl
// has no per-app keychain reset, and neither has idb.
func (d *Driver) ResetKeychain(ctx context.Context, target drivers.Target) error {
	res := d.exec.Run(ctx, "xcrun", "simctl", "keychain", simUDID(target), "reset")
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}

func (d *Driver) AddMedia(ctx context.Context, target drivers.Target, paths []string) error {
	if len(paths) == 0 {
		return errors.New("simctl: addmedia needs at least one file")
	}
	res := d.exec.Run(ctx, "xcrun", append([]string{"simctl", "addmedia", simUDID(target)}, paths...)...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}

func (d *Driver) Push(ctx context.Context, target drivers.Target, bundleID string, payloadPath string) error {
	args := []string{"simctl", "push", simUDID(target)}
	if bundleID != "" {
		args = append(args, bundleID)
	}
	res := d.exec.Run(ctx, "xcrun", append(args, payloadPath)...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}
