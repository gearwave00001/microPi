package workflows

import "strings"

// µPi: fan-out shapes shared by /hydra, /formal-design, and /sketchpad.
//
// Varied (default): peers cover distinct angles on the main provider.
// Council: every configured peer route processes the full angle set,
// dispatched angle-by-angle so each route's capacity queues per wave.
// Focus-panel: every configured peer route receives the identical brief,
// so differences in answers reflect the model, not the question.
// Council and focus-panel are mutually exclusive; both require
// workflows.hydra.peerRoutes.
type fanOutShape int

const (
	fanOutVaried fanOutShape = iota
	fanOutCouncil
	fanOutFocusPanel
)

func (s fanOutShape) requiresRoutes() bool {
	return s == fanOutCouncil || s == fanOutFocusPanel
}

func (s fanOutShape) name() string {
	switch s {
	case fanOutCouncil:
		return "council"
	case fanOutFocusPanel:
		return "focus-panel"
	default:
		return "varied"
	}
}

// resolveFanOut converts the --council / --focus-panel flags into a shape.
// ok is false when both flags are given.
func resolveFanOut(council, focusPanel bool) (fanOutShape, bool) {
	switch {
	case council && focusPanel:
		return fanOutVaried, false
	case council:
		return fanOutCouncil, true
	case focusPanel:
		return fanOutFocusPanel, true
	default:
		return fanOutVaried, true
	}
}

// fanOutRouteList renders the configured peer routes for prompt text, with
// the pin/queue discipline every route launch must follow.
func fanOutRouteList(routes []string) string {
	return strings.Join(routes, ", ")
}

func fanOutRoutePin(routes []string) string {
	return "host pinned to its route in " + fanOutRouteList(routes) + "; if a route is full, let the launch queue — never move a peer to a different route"
}
