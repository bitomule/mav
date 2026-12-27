package drivers

// TargetKind discriminates simulator vs physical device. A few drivers (axe)
// happen to work on both; most are tied to one.
type TargetKind string

const (
	KindSim    TargetKind = "sim"
	KindDevice TargetKind = "device"
	// KindMac is an app running on the Mac itself. It behaves like
	// KindDevice more than KindSim: it is a real, shared machine, not a
	// disposable one, so it admits no erase, no matrix, no lease. The
	// disposable macOS variant is a VM, and that comes later.
	KindMac TargetKind = "mac"
)

// Target is the device/sim a driver operates on for a single call. It replaces
// passing the bulky Config struct around: callers extract just what drivers
// need.
type Target struct {
	Kind         TargetKind
	UDID         string
	Name         string
	Runtime      string // simulator runtime (e.g. "iOS-26-2"), empty for device
	BundleID     string
	Locale       string
	Language     string
	InputContext *InputContext

	// AppPath and PID identify a macOS app, which has no UDID: its
	// identity is the .app path and the live process. They are added
	// ALONGSIDE UDID, not in its place, because an iOS target leaves them
	// empty and a macOS one leaves UDID empty.
	AppPath string
	PID     int
}

// IsSim is a convenience for the common branch.
func (t Target) IsSim() bool { return t.Kind == KindSim }

// IsDevice mirrors IsSim.
func (t Target) IsDevice() bool { return t.Kind == KindDevice }

// IsMac reports whether the target is an app on the host Mac.
func (t Target) IsMac() bool { return t.Kind == KindMac }

// --- input specs ---------------------------------------------------------

// TapSpec describes a single tap. Either Coord OR Selector should be set;
// drivers that only support one path inspect which fields are populated.
type TapSpec struct {
	Selector                  ElementSelector
	X, Y                      int // when Selector is zero-valued, the tap is by coordinate
	Duration                  int // ms; 0 = default
	Count, Touches            int
	ElementType, TapStyle     string
	SemanticPress             bool
	PreDelayMs, PostDelayMs   int
	WaitTimeout, PollInterval float64
}

// ElementSelector identifies a UI element semantically. Drivers match fields
// in priority order: ID, then Text, then Value. Empty fields are ignored.
type ElementSelector struct {
	ID    string
	Text  string
	Value string
}

// IsZero reports whether the selector has no matching criteria.
func (s ElementSelector) IsZero() bool {
	return s.ID == "" && s.Text == "" && s.Value == ""
}

// SwipeSpec describes a single-finger swipe.
type SwipeSpec struct {
	Delta, PreDelayMs, PostDelayMs int
	UntilID, UntilLabel            string
	MaxSwipes                      int
	Direction                      string // "up"|"down"|"left"|"right" or empty when start/end are set
	StartX, StartY                 int
	EndX, EndY                     int
	DurationMs                     int
}

type DragSpec struct {
	Steps, PreDelayMs, PostDelayMs int
	StartX, StartY                 int
	EndX, EndY                     int
	DurationMs                     int
	PressMs                        int
	HoldMs                         int
}

type PathPoint struct {
	X, Y       int
	DurationMs int
}

type DragPathSpec struct {
	Points []PathPoint
}

// PinchSpec is a two-finger pinch centred at (X, Y) with Scale > 1 to zoom in
// and Scale < 1 to zoom out.
type PinchSpec struct {
	Radius     int
	X, Y       int
	Scale      float64
	PanX, PanY int     // optional drift during the pinch
	Angle      float64 // direction of the finger axis, degrees clockwise from +X
	DurationMs int
}

// RotateSpec is a two-finger rotation around (X, Y) by Degrees.
type RotateSpec struct {
	Radius     int
	X, Y       int
	Degrees    float64
	DurationMs int
}

// TwoFingerPanSpec moves both fingers in parallel from (X, Y) by (PanX, PanY).
type TwoFingerPanSpec struct {
	Radius     int
	X, Y       int
	PanX, PanY int
	Angle      float64
	DurationMs int
	HoldMs     int // optional hold at the end before lift
}

// TextSpec is the body of a type/erase call.
type TextSpec struct {
	Text     string
	Selector ElementSelector // optional: type into a specific field
	Focused  bool            // if true, target the currently focused field
	// Deletions is how many single-character deletions one Erase call should
	// send. Zero leaves the driver to pick its own bound. The caller sets it
	// because the caller is the one that read the field and knows how much
	// is in it; a driver guessing a fixed count is how an erase ended up
	// stopping half way through a long value.
	Deletions int
}

// TreeSpec controls how the accessibility tree is collected.
type TreeSpec struct {
	IncludeSystem bool // if true, expose SpringBoard / system UI nodes
	MaxElements   int  // 0 = driver default (typically 80)
}

// ScreenshotSpec is a placeholder for future options (region, scale).
type ScreenshotSpec struct {
	OutPath string // absolute path; drivers write the PNG here
}

// HingeSpec moves a foldable's hinge to a named pose or an angle. Both empty
// reads the hinge without moving it.
type HingeSpec struct {
	Pose     string   // closed | open | flat
	Angle    *float64 // 0–180 degrees
	Duration float64  // seconds the sweep takes; 0 is the driver's default
}

// HingeState is the hinge as read back. Angle is nil when the device would not
// say, which happens for a while after its input was healed.
type HingeState struct {
	Angle *float64
}

// LogStreamSpec configures a tail of device/sim logs.
type LogStreamSpec struct {
	OutPath  string
	BundleID string // optional: filter to a single app
}

// VideoSpec configures a video recording.
type VideoSpec struct {
	OutPath, LogPath    string
	FPS, Quality        int
	Scale               float64
	FollowActiveDisplay bool
}

// CrashSpec scopes a crash fetch.
type CrashSpec struct {
	BundleID string
	OutDir   string // where to write .ips files + summaries
}

// LaunchSpec is the body of an app launch.
type LaunchSpec struct {
	BundleID string
	Args     []string
	Env      map[string]string
}

// InstallSpec describes an .app/.ipa install.
type InstallSpec struct {
	Path string
}

// StatusBarSpec is the set of status bar fields to override. Empty fields are
// left untouched, so a caller can override the clock alone.
type StatusBarSpec struct {
	Time         string
	DataNetwork  string
	WifiMode     string
	WifiBars     string
	CellularMode string
	CellularBars string
	OperatorName string
	BatteryState string
	BatteryLevel string
}

// NetworkCaptureSpec configures a HAR-style traffic capture.
type NetworkCaptureSpec struct {
	OutPath    string // .har destination
	LogPath    string // optional process log destination
	ListenPort int    // sim only; 0 = pick free
}

// HardwareButton enumerates physical/simulator buttons.
type HardwareButton string

const (
	BtnHome       HardwareButton = "home"
	BtnLock       HardwareButton = "lock"
	BtnVolumeUp   HardwareButton = "volume_up"
	BtnVolumeDown HardwareButton = "volume_down"
)
