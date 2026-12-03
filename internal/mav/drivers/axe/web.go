package axe

import (
	"context"

	"github.com/bitomule/mav/internal/mav/drivers"
)

// MinimumWebVersion is the first AXe whose agent capture lists web controls
// (`describe-ui --agent --web`). It is a feature floor, not MinimumVersion:
// an older AXe 2 still drives everything else, it just cannot see web pages.
const MinimumWebVersion = "2.1.0"

// WebSupported reports whether an AXe version can list web controls.
func WebSupported(version string) bool {
	return version != "" && drivers.VersionAtLeast(version, MinimumWebVersion)
}

// WebReferenceSnapshot captures the checked snapshot with the controls of the
// web content on screen as w refs. Web views, Safari and the sign-in sheets of
// ASWebAuthenticationSession render in another process, so the ordinary tree
// shows at most their host view; AXe finds each page by hit testing and walks
// it for the controls a tap would reach. Page text is not listed.
func (d *Driver) WebReferenceSnapshot(ctx context.Context, t drivers.Target) (drivers.ReferenceSnapshot, error) {
	if version := d.health.Tools["axe.version"]; version != "" && !WebSupported(version) {
		return drivers.ReferenceSnapshot{}, &drivers.DriverError{Driver: ID, Code: "axe_web_unsupported", Message: "AXe " + version + " cannot read web content; AXe >= " + MinimumWebVersion + " is required", Delivery: drivers.DeliveryNotSent}
	}
	return d.referenceSnapshot(ctx, t, true)
}
