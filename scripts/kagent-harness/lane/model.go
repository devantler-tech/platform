package lane

import (
	"fmt"
	"os"
	"regexp"
	"slices"

	"github.com/anthropics/anthropic-sdk-go/option"
)

const (
	// effortVariable holds the effort every model call of the lane asks for.
	// kagent's ModelConfig has no field for it.
	effortVariable = "LANE_MODEL_EFFORT"
	// fallbackVariable names the model Anthropic serves a call with when the
	// lane's own model declines it. kagent's ModelConfig has no field for it.
	fallbackVariable = "LANE_FALLBACK_MODEL"
	// fallbackBeta is the beta the Messages API takes `fallbacks` under.
	fallbackBeta = "server-side-fallback-2026-07-01"
)

var (
	efforts   = []string{"low", "medium", "high", "xhigh", "max"}
	modelName = regexp.MustCompile(`^claude-[a-z0-9-]+$`)
)

// ModelOptions returns what the lane adds to every Anthropic model call: the
// effort and the fallback model its harness names. An unset variable adds
// nothing, and a value that is not an effort or a model name is an error, so a
// typo stops the harness instead of running at another effort.
//
// The fallback is Anthropic's own: it serves a call the first model declined,
// at the same effort, and never one that was rate limited or failed.
func ModelOptions() ([]option.RequestOption, error) {
	var opts []option.RequestOption
	if effort := os.Getenv(effortVariable); effort != "" {
		if !slices.Contains(efforts, effort) {
			return nil, fmt.Errorf("%s is not an effort: %q", effortVariable, effort)
		}
		opts = append(opts, option.WithJSONSet("output_config.effort", effort))
	}
	if fallback := os.Getenv(fallbackVariable); fallback != "" {
		if !modelName.MatchString(fallback) {
			return nil, fmt.Errorf("%s is not a model name: %q", fallbackVariable, fallback)
		}
		opts = append(opts,
			option.WithHeaderAdd("anthropic-beta", fallbackBeta),
			option.WithJSONSet("fallbacks", []map[string]string{{"model": fallback}}),
		)
	}
	return opts, nil
}
