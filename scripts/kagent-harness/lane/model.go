package lane

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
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

// served holds the models Anthropic answered the turn's calls with, in the
// order first seen. One turn runs at a time, so the list is the turn's own.
var served struct {
	sync.Mutex
	models []string
}

// Served records the model one Anthropic reply names as its own. That is the
// model that served the call, which is the fallback when the lane's model
// declined it. native-lane.patch calls it for every reply. A value that is
// not a model name is left out, so the turn's note carries only names.
func Served(model string) {
	if !modelName.MatchString(model) {
		return
	}
	served.Lock()
	defer served.Unlock()
	if !slices.Contains(served.models, model) {
		served.models = append(served.models, model)
	}
}

// ServedFallback records the model a streamed reply's fallback block hands the
// reply to. The block is how a stream names a model that takes over after the
// first event named the one that was asked. native-lane.patch calls it with
// each content block a stream starts; a block of another type is ignored.
func ServedFallback(blockType, block string) {
	if blockType != "fallback" {
		return
	}
	var handover struct {
		To struct {
			Model string `json:"model"`
		} `json:"to"`
	}
	if json.Unmarshal([]byte(block), &handover) == nil {
		Served(handover.To.Model)
	}
}

// takeServed returns the models recorded since it was last called.
func takeServed() []string {
	served.Lock()
	defer served.Unlock()
	models := served.models
	served.models = nil
	return models
}

// servedNote is what a turn's transcript carries on the models that served it and
// on the effort its calls asked for, or nothing when no Anthropic reply was seen.
// A reply does not name its effort. A lane that names none is "unknown": the
// provider's default applies.
func servedNote(models []string) string {
	if len(models) == 0 {
		return ""
	}
	effort := os.Getenv(effortVariable)
	if !slices.Contains(efforts, effort) {
		effort = "unknown"
	}
	return "[lane] this turn was served by " + strings.Join(models, ", ") +
		"\n[lane] this turn ran at " + effort + " effort"
}
