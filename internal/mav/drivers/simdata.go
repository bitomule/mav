package drivers

import "context"

// Simulator data surfaces: what an app is allowed to do, and what the system
// hands it, set from outside the app. They are CoreSimulator-only knobs; a
// physical device has no equivalent a driver can reach without a prompt.
//
// simctl covers most of them and is canonical where it does. idb is the only
// driver that can grant notifications or camera (simctl privacy has no such
// service) and the only one that can simulate a memory warning, so those are
// capabilities of their own: the router then sends exactly those to idb and
// keeps everything else on the driver that ships with Xcode.
const (
	CapPermissions            Capability = "device.permissions"              // simctl privacy services
	CapNotificationPermission Capability = "device.permission.notifications" // idb approve/revoke notification
	CapCameraPermission       Capability = "device.permission.camera"        // idb approve/revoke camera
	CapKeychainReset          Capability = "device.keychain_reset"
	CapMediaAdd               Capability = "device.media_add"
	CapPush                   Capability = "device.push"
	CapMemoryWarning          Capability = "device.memory_warning"
)

// PermissionAction is what to do with a permission. The names are simctl's,
// which are the clearest of the two vocabularies.
type PermissionAction string

const (
	PermissionGrant  PermissionAction = "grant"  // allowed, no prompt
	PermissionRevoke PermissionAction = "revoke" // denied, no prompt
	PermissionReset  PermissionAction = "reset"  // undecided: the app prompts on next use
)

// PermissionDriver changes an app's permissions for services named in the
// driver's own vocabulary ("location-always" for simctl, "notification" for
// idb). Translating mav's names is the caller's job, so a driver never guesses
// what a name it does not know was meant to be.
type PermissionDriver interface {
	Driver
	SetPermission(ctx context.Context, target Target, bundleID string, action PermissionAction, services []string) error
}

// KeychainResetDriver empties the simulator's keychain, which survives an
// uninstall and so survives clearState.
type KeychainResetDriver interface {
	Driver
	ResetKeychain(ctx context.Context, target Target) error
}

// MediaAddDriver imports photos, videos (and, for simctl, vCard contacts)
// into the simulator's libraries.
type MediaAddDriver interface {
	Driver
	AddMedia(ctx context.Context, target Target, paths []string) error
}

// PushDriver delivers a simulated push notification payload (a JSON file
// with an "aps" object) to an app.
type PushDriver interface {
	Driver
	Push(ctx context.Context, target Target, bundleID string, payloadPath string) error
}

// MemoryWarningDriver posts the system memory warning the Simulator menu
// sends, so an app's didReceiveMemoryWarning paths can be exercised.
type MemoryWarningDriver interface {
	Driver
	SimulateMemoryWarning(ctx context.Context, target Target) error
}
