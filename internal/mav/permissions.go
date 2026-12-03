package mav

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/bitomule/mav/internal/mav/drivers"
)

// App permissions granted before launch, so a flow that does not test a
// permission prompt never meets one.
//
// mav names services the way a flow author thinks of them and translates each
// to the driver that can set it: `simctl privacy` for what CoreSimulator's TCC
// tooling covers, idb for notifications and camera, which simctl has no
// service for. The whole set is routed before anything is applied, so a set
// that cannot be applied in full is refused up front instead of half-granted.

// permissionRule maps one mav value of one service onto a driver call.
type permissionRule struct {
	cap     drivers.Capability
	action  drivers.PermissionAction
	service string // the driver's own name for it
}

// permissionServices lists, for each mav service, what each value means.
// "allow", "deny" and "unset" are the common vocabulary; location, contacts
// and photos add the finer grants simctl distinguishes.
var permissionServices = map[string]map[string]permissionRule{
	"calendar":      simplePermission("calendar"),
	"media-library": simplePermission("media-library"),
	"microphone":    simplePermission("microphone"),
	"motion":        simplePermission("motion"),
	"reminders":     simplePermission("reminders"),
	"siri":          simplePermission("siri"),
	"contacts": withPermissionValues(simplePermission("contacts"), map[string]permissionRule{
		"limited": {drivers.CapPermissions, drivers.PermissionGrant, "contacts-limited"},
	}),
	"photos": withPermissionValues(simplePermission("photos"), map[string]permissionRule{
		"add": {drivers.CapPermissions, drivers.PermissionGrant, "photos-add"},
	}),
	"location": withPermissionValues(simplePermission("location"), map[string]permissionRule{
		"always": {drivers.CapPermissions, drivers.PermissionGrant, "location-always"},
		"inuse":  {drivers.CapPermissions, drivers.PermissionGrant, "location"},
	}),
	// idb approves, and its revoke returns the permission to undecided (the
	// app prompts again): measured on an iOS 26.4 simulator, a revoked
	// notification and camera read notDetermined, not denied. There is no
	// tool that stores a refusal for these two, so deny is not offered.
	"notifications": {
		"allow": {drivers.CapNotificationPermission, drivers.PermissionGrant, "notification"},
		"unset": {drivers.CapNotificationPermission, drivers.PermissionReset, "notification"},
	},
	"camera": {
		"allow": {drivers.CapCameraPermission, drivers.PermissionGrant, "camera"},
		"unset": {drivers.CapCameraPermission, drivers.PermissionReset, "camera"},
	},
}

func simplePermission(service string) map[string]permissionRule {
	return map[string]permissionRule{
		"allow": {drivers.CapPermissions, drivers.PermissionGrant, service},
		"deny":  {drivers.CapPermissions, drivers.PermissionRevoke, service},
		"unset": {drivers.CapPermissions, drivers.PermissionReset, service},
	}
}

func withPermissionValues(base, extra map[string]permissionRule) map[string]permissionRule {
	for value, rule := range extra {
		base[value] = rule
	}
	return base
}

// permissionsAll is what `permissions: all` grants: every simctl service in
// one call, plus the two only idb can grant.
var permissionsAll = []permissionRule{
	{drivers.CapPermissions, drivers.PermissionGrant, "all"},
	{drivers.CapNotificationPermission, drivers.PermissionGrant, "notification"},
	{drivers.CapCameraPermission, drivers.PermissionGrant, "camera"},
}

// permissionPlan is a validated permission request.
type permissionPlan struct {
	spec  string // canonical: "all" or "camera=allow,location=always"
	rules []permissionRule
	// services keeps the mav service name of each rule, for messages.
	services []string
}

func (p *permissionPlan) empty() bool { return p == nil || len(p.rules) == 0 }

func permissionServiceNames() []string {
	names := make([]string, 0, len(permissionServices))
	for name := range permissionServices {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func permissionValueNames(service string) []string {
	values := make([]string, 0, len(permissionServices[service]))
	for value := range permissionServices[service] {
		values = append(values, value)
	}
	sort.Strings(values)
	return values
}

// parsePermissions reads `all` or `service=value[,service=value...]`. Entries
// come out sorted by service, so the same request is the same command line
// whatever order it was written in.
func parsePermissions(raw string) (*permissionPlan, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("permissions is empty; use all or service=value, such as notifications=allow")
	}
	if raw == "all" {
		services := []string{"all", "notifications", "camera"}
		return &permissionPlan{spec: "all", rules: append([]permissionRule(nil), permissionsAll...), services: services}, nil
	}
	values := map[string]string{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		service, value, ok := strings.Cut(entry, "=")
		service, value = strings.TrimSpace(service), strings.ToLower(strings.TrimSpace(value))
		if !ok || service == "" || value == "" {
			return nil, fmt.Errorf("permission %q is not service=value", entry)
		}
		if service == "all" {
			return nil, fmt.Errorf("all is the whole set on its own (permissions: all), not a service")
		}
		if _, known := permissionServices[service]; !known {
			return nil, fmt.Errorf("permission service %q is unknown; known: %s", service, strings.Join(permissionServiceNames(), ","))
		}
		if _, known := permissionServices[service][value]; !known {
			hint := ""
			if value == "deny" {
				hint = " (no tool can store a refusal for it: idb approves it or returns it to undecided)"
			}
			return nil, fmt.Errorf("permission %s=%s is not supported%s; %s takes %s", service, value, hint, service, strings.Join(permissionValueNames(service), "|"))
		}
		if previous, dup := values[service]; dup && previous != value {
			return nil, fmt.Errorf("permission %s is given twice (%s and %s)", service, previous, value)
		}
		values[service] = value
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("permissions is empty; use all or service=value, such as notifications=allow")
	}
	services := make([]string, 0, len(values))
	for service := range values {
		services = append(services, service)
	}
	sort.Strings(services)
	plan := &permissionPlan{}
	parts := make([]string, 0, len(services))
	for _, service := range services {
		plan.rules = append(plan.rules, permissionServices[service][values[service]])
		plan.services = append(plan.services, service)
		parts = append(parts, service+"="+values[service])
	}
	plan.spec = strings.Join(parts, ",")
	return plan, nil
}

// permissionStep groups the rules one driver applies in one call.
type permissionStep struct {
	driver   drivers.PermissionDriver
	action   drivers.PermissionAction
	services []string
}

// routePermissions finds a driver for every rule before anything runs. A
// missing driver fails the whole plan and says which service needed it.
func (c CLI) routePermissions(ctx context.Context, target drivers.Target, plan *permissionPlan) ([]permissionStep, map[string]string, error) {
	router := c.router()
	var steps []permissionStep
	used := map[string]string{}
	for i, rule := range plan.rules {
		driver, rejected, err := router.Route(ctx, rule.cap, target, "")
		if err != nil {
			fields := map[string]string{"service": plan.services[i], "capability": string(rule.cap), "next": permissionDriverNext(rule.cap, rejected)}
			return nil, nil, &permissionError{code: "permissions_driver_missing", fields: fields}
		}
		setter, ok := driver.(drivers.PermissionDriver)
		if !ok {
			return nil, nil, &permissionError{code: "permissions_driver_missing", fields: map[string]string{"service": plan.services[i], "driver": driver.ID()}}
		}
		used[plan.services[i]] = driver.ID()
		merged := false
		for j := range steps {
			if steps[j].driver.ID() == driver.ID() && steps[j].action == rule.action {
				steps[j].services = append(steps[j].services, rule.service)
				merged = true
				break
			}
		}
		if !merged {
			steps = append(steps, permissionStep{driver: setter, action: rule.action, services: []string{rule.service}})
		}
	}
	return steps, used, nil
}

func permissionDriverNext(cap drivers.Capability, rejected []drivers.DriverRejection) string {
	switch cap {
	case drivers.CapNotificationPermission, drivers.CapCameraPermission:
		for _, r := range rejected {
			if r.ID == "idb" && strings.HasPrefix(r.Reason, string(drivers.HealthBroken)) {
				return "mav setup --install idb (the installed idb is below mav's floor)"
			}
		}
		return "mav setup --install idb"
	default:
		return "install the Xcode command-line tools so xcrun simctl is available"
	}
}

type permissionError struct {
	code   string
	fields map[string]string
}

func (e *permissionError) Error() string {
	parts := []string{e.code}
	for _, key := range []string{"service", "driver", "stderr"} {
		if value := e.fields[key]; value != "" {
			parts = append(parts, key+"="+value)
		}
	}
	return strings.Join(parts, " ")
}

// applyPermissions runs the routed steps in order and stops at the first that
// fails. It records each call in the run's command trail.
func (c CLI) applyPermissions(ctx context.Context, cfg Config, run RunState, plan *permissionPlan) CommandResult {
	target := targetFromConfig(cfg)
	steps, _, err := c.routePermissions(ctx, target, plan)
	if err != nil {
		result := CommandResult{Stderr: err.Error(), Code: 1, Err: err}
		appendCommand(run, "launch.permissions "+plan.spec, result)
		return result
	}
	for _, step := range steps {
		label := fmt.Sprintf("launch.permissions %s %s %s", step.driver.ID(), step.action, strings.Join(step.services, ","))
		if setErr := step.driver.SetPermission(ctx, target, cfg.BundleID, step.action, step.services); setErr != nil {
			result := CommandResult{Stderr: setErr.Error(), Code: 1, Err: setErr}
			appendCommand(run, label, result)
			return result
		}
		appendCommand(run, label, CommandResult{})
	}
	return CommandResult{}
}

// parseOpenPermissions validates --permissions for open before open changes
// anything, the target selection included. It returns nil when no
// permissions were asked for. A refusal has already been written.
func (c CLI) parseOpenPermissions(raw string, noRelaunch bool) (*permissionPlan, bool, error) {
	if raw == "" {
		return nil, true, nil
	}
	if noRelaunch {
		return nil, false, Fail("open_flags_invalid", map[string]string{"usage": "--no-relaunch cannot be combined with --permissions: permissions are set before the app launches"}).Write(c.Stdout)
	}
	plan, err := parsePermissions(raw)
	if err != nil {
		return nil, false, Fail("permissions_invalid", map[string]string{"permissions": raw, "error": err.Error()}).Write(c.Stdout)
	}
	return plan, true, nil
}

// checkOpenPermissions refuses a plan that cannot be applied in full on the
// resolved target: it is a simulator, there is a bundle id to grant to, and
// every service has a driver. It runs before the launch recipe, so nothing
// is installed, granted or launched for a request that would stop halfway.
func (c CLI) checkOpenPermissions(ctx context.Context, cfg Config, plan *permissionPlan) (map[string]string, bool, error) {
	switch targetKind(cfg) {
	case drivers.KindSim:
	case drivers.KindMac:
		return nil, false, Fail("permissions_unsupported_on_macos", map[string]string{"next": "macOS permissions are granted in System Settings"}).Write(c.Stdout)
	default:
		return nil, false, Fail("permissions_unsupported_on_device", map[string]string{"next": "permissions can be preset on a simulator only; select one with mav sim select"}).Write(c.Stdout)
	}
	if strings.TrimSpace(cfg.BundleID) == "" {
		return nil, false, Fail("permissions_bundle_missing", map[string]string{"next": "set bundle_id in .mav/config.yaml"}).Write(c.Stdout)
	}
	_, used, routeErr := c.routePermissions(ctx, targetFromConfig(cfg), plan)
	if routeErr != nil {
		fields := map[string]string{"permissions": plan.spec}
		code := "permissions_driver_missing"
		if perr, ok := routeErr.(*permissionError); ok {
			code = perr.code
			for key, value := range perr.fields {
				fields[key] = value
			}
		} else {
			fields["error"] = routeErr.Error()
		}
		return nil, false, Fail(code, fields).Write(c.Stdout)
	}
	return used, true, nil
}

// permissionDriverField renders which driver set which service, in service
// order: "camera:idb,location:simctl".
func permissionDriverField(used map[string]string) string {
	services := make([]string, 0, len(used))
	for service := range used {
		services = append(services, service)
	}
	sort.Strings(services)
	parts := make([]string, 0, len(services))
	for _, service := range services {
		parts = append(parts, service+":"+used[service])
	}
	return strings.Join(parts, ",")
}
