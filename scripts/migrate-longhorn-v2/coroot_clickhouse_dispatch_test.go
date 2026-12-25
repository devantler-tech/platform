package main

import (
	"context"
	"errors"
	"slices"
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
			if mode.operation == corootClickHouseResumeOperation {
				env["LONGHORN_CLICKHOUSE_RESUME_SOURCE"] = strings.Repeat("b", 40)
				env["LONGHORN_CLICKHOUSE_RESUME_DIGEST"] = "sha256:" + digest
			}
			getenv := func(key string) string { return env[key] }
			input, err := authorizeCorootClickHouseCutover(getenv)
			if err != nil || input.Ordinal != 1 || input.Confirmation != digest || input.Prior != strings.TrimPrefix(mode.prior, ":") {
				t.Fatalf("fixed protected ClickHouse dispatch must parse its exact scope: %v", err)
			}
			if mode.operation == corootClickHouseResumeOperation {
				if input.RuntimeSource != env["LONGHORN_CLICKHOUSE_RESUME_SOURCE"] || input.DispatchSource != env["GITHUB_SHA"] ||
					input.AppliedDigest != env["LONGHORN_CLICKHOUSE_RESUME_DIGEST"] {
					t.Fatal("ClickHouse recovery did not bind the tested runtime, workflow and artifact")
				}
				for _, key := range []string{"LONGHORN_CLICKHOUSE_RESUME_SOURCE", "LONGHORN_CLICKHOUSE_RESUME_DIGEST"} {
					valid := env[key]
					env[key] = ""
					if _, err := authorizeCorootClickHouseCutover(getenv); err == nil {
						t.Fatalf("ClickHouse recovery accepted missing %s", key)
					}
					env[key] = valid
				}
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

func TestClickHouseResumeRefusesAnUnverifiedActiveRelease(t *testing.T) {
	env := dispatchFixture()
	env["LONGHORN_V2_NODE"] = ""
	env["LONGHORN_V2_OPERATION"] = corootClickHouseResumeOperation
	digest := strings.Repeat("a", 64)
	env["LONGHORN_V2_CONFIRM"] = corootClickHouseResumeOperation + ":1:" + digest + ":2345"
	env["LONGHORN_CLICKHOUSE_RESUME_SOURCE"] = strings.Repeat("b", 40)
	env["LONGHORN_CLICKHOUSE_RESUME_DIGEST"] = "sha256:" + digest
	env["HCLOUD_TOKEN"] = "fixture-only"
	getenv := func(key string) string { return env[key] }
	reads := 0
	c := client{context: "admin@prod", run: func(_ context.Context, payload []byte, program string, args ...string) ([]byte, error) {
		want := []string{"--context=admin@prod", "--request-timeout=20s", "get", fleetDMFluxSourceKind, fleetDMFluxNamespace,
			"--output=json", "--namespace=flux-system"}
		if payload != nil || program != "kubectl" || !slices.Equal(args, want) {
			t.Fatalf("an unverified release reached another command: %s %v", program, args)
		}
		reads++
		return []byte("{}"), nil
	}}
	if _, err := dispatchCorootClickHouseCutover(t.Context(), c, getenv); !errors.Is(err, errStorageMigrationRelease) || reads != 1 {
		t.Fatalf("the active artifact must be verified before reading or changing ClickHouse storage: %v", err)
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
