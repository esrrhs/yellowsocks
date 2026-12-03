package guiapp

import (
	"errors"

	"github.com/esrrhs/yellowsocks/core"
	"github.com/esrrhs/yellowsocks/core/route"
)

// routePolicyOverride is the seam that lets an optional, build-tagged overlay
// restore rule-based split routing. It is nil in every build shipped from this
// repository, so the engine keeps its default policy: proxy everything except
// private, loopback and reserved ranges. No domain tables, CIDR allow-lists or
// GeoIP data live in this project; the override is only ever set by a local
// overlay that an operator builds for themselves.
var routePolicyOverride route.Policy

// applyRoutePolicyOverride installs the overridden policy onto the engine
// config when one was registered. A nil override leaves the engine's built-in
// default in place.
func applyRoutePolicyOverride(cfg *core.EngineConfig) {
	if routePolicyOverride != nil {
		cfg.RoutePolicy = routePolicyOverride
	}
}

// RouteModes reports the routing modes the active policy supports. A policy
// without modes (the built-in default, and therefore every stock build) gets
// nil, which is how the window and the tray know to hide the selector.
func (a *App) RouteModes() []string {
	if eng := a.routeEngine(); eng != nil {
		return eng.RouteModes()
	}
	if _, ok := routePolicyOverride.(route.ModeSwitcher); ok {
		return route.Modes
	}
	return nil
}

// RouteMode reports the active routing mode, or "" when there is none.
func (a *App) RouteMode() string {
	if eng := a.routeEngine(); eng != nil {
		return eng.RouteMode()
	}
	if switcher, ok := routePolicyOverride.(route.ModeSwitcher); ok {
		return switcher.RouteMode()
	}
	return ""
}

// SetRouteMode switches rule/global/direct on the running engine. Before the
// engine starts it falls back to the build-time override, so a click made
// while it is down still lands on the policy that will be used next.
func (a *App) SetRouteMode(mode string) error {
	if eng := a.routeEngine(); eng != nil {
		return eng.SetRouteMode(mode)
	}
	if switcher, ok := routePolicyOverride.(route.ModeSwitcher); ok {
		return switcher.SetRouteMode(mode)
	}
	return errors.New("routing modes are not available in this build")
}

// routeEngine returns the running engine, or nil. The App lock is taken here
// so callers outside the GUI (tray, status) never read a stale pointer.
func (a *App) routeEngine() *core.Engine {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.running {
		return nil
	}
	return a.engine
}
