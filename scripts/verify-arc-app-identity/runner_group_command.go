package main

import (
	"encoding/hex"
	"fmt"
	"io"
	"os"
)

// The group command has its own exact workflow binding and verdict whitelist.
// Identity-only success cannot satisfy a runner-group capability proof.
func runRunnerGroup(args []string, root string, output io.Writer, runtime func(configuration, runnerGroupMode) outcome) int {
	result := outcome("HOLD_INVOCATION")
	var mode runnerGroupMode
	preflight := false
	if len(args) == 1 {
		var confirmation string
		switch args[0] {
		case "--preflight-runner-group":
			preflight = true
		case "--observe-runner-group":
			mode, confirmation = observeGroup, "observe-arc-runner-group"
		case "--verify-runner-group":
			mode, confirmation = verifyGroup, "verify-arc-runner-group-capability"
		}
		if preflight || (mode != "" && protectedRunnerGroupInvocation(confirmation)) {
			config, status := loadConfiguration(root)
			result = status
			if status == pass {
				if preflight {
					result = "TRANSPORT_CONFIG_READY"
				} else {
					result = runtime(config, mode)
				}
			}
		}
	}
	switch result {
	case "OBSERVED_EXISTING", "HOLD_GROUP_ABSENT":
		if mode != observeGroup {
			result = failAPI
		}
	case "PASS_EXISTING", "PASS_DISPOSABLE":
		if mode != verifyGroup {
			result = failAPI
		}
	case "TRANSPORT_CONFIG_READY":
		if !preflight {
			result = failAPI
		}
	case "HOLD_CAPABILITY", "HOLD_OWNERSHIP", "HOLD_INVOCATION", "HOLD_READER", holdTransport, holdEntry, failTransport, failIdentity, failAPI, failCleanup, failConfig:
	case pass:
		result = "HOLD_CAPABILITY"
	default:
		result = failAPI
	}
	_, _ = fmt.Fprintf(output, "ARC_RUNNER_GROUP_CAPABILITY=%s\n", result)
	if result == "OBSERVED_EXISTING" || result == "PASS_EXISTING" || result == "PASS_DISPOSABLE" || result == "TRANSPORT_CONFIG_READY" {
		return 0
	}
	return 1
}

func protectedRunnerGroupInvocation(confirmation string) bool {
	for name, expected := range map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1",
		"ARC_RUNNER_GROUP_CONFIRM": confirmation,
		"GITHUB_WORKFLOW_REF":      "devantler-tech/platform/.github/workflows/verify-arc-runner-group-capability.yaml@refs/heads/main",
	} {
		if os.Getenv(name) != expected {
			return false
		}
	}
	if _, err := positiveID(os.Getenv("GITHUB_RUN_ID")); err != nil {
		return false
	}
	sha := os.Getenv("GITHUB_SHA")
	if len(sha) != 40 || sha != os.Getenv("GITHUB_WORKFLOW_SHA") {
		return false
	}
	_, err := hex.DecodeString(sha)
	return err == nil
}
