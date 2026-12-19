package lane

import (
	"fmt"
	"os"
	"regexp"
	"slices"
)

const (
	// effortVariable holds the effort every model call of the lane asks for.
	// kagent's ModelConfig has no field for it.
	effortVariable = "LANE_MODEL_EFFORT"
	// fallbackVariable names the model Anthropic serves a call with when the
	// lane's own model declines it. kagent's ModelConfig has no field for it.
	fallbackVariable = "LANE_FALLBACK_MODEL"
	// FallbackBeta is the beta the Messages API takes `fallbacks` under.
	FallbackBeta = "server-side-fallback-2026-07-01"
)

var (
	efforts   = []string{"low", "medium", "high", "xhigh", "max"}
	modelName = regexp.MustCompile(`^claude-[a-z0-9-]+$`)
)

// ModelSettings returns the effort and the fallback model the harness names for
// the lane's Anthropic model calls. An unset variable is empty, and a value that
// is not an effort or a model name is an error, so a typo stops the harness
// instead of running at another effort. native-lane.patch hands both to
// kagent's Anthropic client: the lane itself does not import Anthropic's SDK.
//
// The fallback is Anthropic's own: it serves a call the first model declined,
// at the same effort, and never one that was rate limited or failed.
func ModelSettings() (effort, fallback string, err error) {
	effort = os.Getenv(effortVariable)
	if effort != "" && !slices.Contains(efforts, effort) {
		return "", "", fmt.Errorf("%s is not an effort: %q", effortVariable, effort)
	}
	fallback = os.Getenv(fallbackVariable)
	if fallback != "" && !modelName.MatchString(fallback) {
		return "", "", fmt.Errorf("%s is not a model name: %q", fallbackVariable, fallback)
	}
	return effort, fallback, nil
}
