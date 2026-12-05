package main

import (
	"strings"
	"testing"
)

func TestClickHouseCutoverRequiresTheConfirmedReviewedDispatch(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, mode := range []struct {
		operation, prior string
	}{
		{corootClickHouseCutoverOperation, ""},
		{corootClickHouseResumeOperation, ":2345"},
		{corootClickHouseRollbackOperation, ":2345"},
	} {
		t.Run(mode.operation, func(t *testing.T) {
			env := dispatchFixture()
			env["LONGHORN_V2_NODE"] = ""
			env["LONGHORN_V2_OPERATION"] = mode.operation
			env["LONGHORN_V2_CONFIRM"] = mode.operation + ":1:" + digest + mode.prior
			getenv := func(key string) string { return env[key] }
			input, err := authorizeCorootClickHouseCutover(getenv)
			if err != nil || input.Ordinal != 1 || input.Confirmation != digest || input.Prior != strings.TrimPrefix(mode.prior, ":") {
				t.Fatalf("fixed protected ClickHouse dispatch must parse its exact scope: %v", err)
			}
			for key, bad := range map[string]string{
				"GITHUB_RUN_ATTEMPT":   "2",
				"GITHUB_REF":           "refs/heads/candidate",
				"LONGHORN_V2_NODE":     "prod-worker-1",
				"LONGHORN_V2_DATABASE": "coroot-db",
				"LONGHORN_V2_CONFIRM":  mode.operation + ":2:" + digest + mode.prior,
			} {
				before := env[key]
				env[key] = bad
				if _, err := authorizeCorootClickHouseCutover(getenv); err == nil {
					t.Fatalf("invalid %s authorized a ClickHouse cutover", key)
				}
				env[key] = before
			}
			env["LONGHORN_V2_CONFIRM"] = mode.operation + ":1:" + digest + ":1234"
			if _, err := authorizeCorootClickHouseCutover(getenv); err == nil {
				t.Fatal("the current attempt must never act as its own predecessor")
			}
		})
	}
}

func TestClickHouseRollbackRefusesToReopenTheOriginalAfterClaimRelease(t *testing.T) {
	for _, phase := range []string{"claims-released", "replacement-created", "member-released", "complete"} {
		if (corootClickHouseCutoverRecord{Phase: phase}).canReopenOriginal() {
			t.Fatalf("the old source must not reopen from phase %s", phase)
		}
	}
	if !(corootClickHouseCutoverRecord{Phase: "copy-verified"}).canReopenOriginal() {
		t.Fatal("a completed copy must still permit reopening the verified original claim")
	}
}
