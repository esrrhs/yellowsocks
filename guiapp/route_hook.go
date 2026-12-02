package guiapp

import (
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
