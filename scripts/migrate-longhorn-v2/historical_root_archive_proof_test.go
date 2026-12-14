package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHistoricalRootArchiveProofRequiresExactHostedAttempt(t *testing.T) {
	const run = "12345"
	const job = "67890"
	source, current, digest := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 64)
	stamp := "2026-12-14T05:10:08.046242Z "
	verdict := "HISTORICAL_ROOT_DIGEST=VERIFIED bytes=2147483648 copies=2 sha256=" + digest + " writes=0"
	for _, trial := range []struct {
		name        string
		mutation    string
		wantBinding bool
	}{
		{name: "authenticated", wantBinding: true},
		{name: "producer rerun", mutation: "second attempt"},
		{name: "wrong producing workflow", mutation: "workflow"},
		{name: "unverified proof commit", mutation: "signature"},
		{name: "proof src is not a main ancestor", mutation: "ancestry"},
		{name: "read path changed since proof", mutation: "changed path"},
		{name: "job count truncated", mutation: "count"},
		{name: "job belongs to another run", mutation: "job run"},
		{name: "verification step skipped", mutation: "skip"},
		{name: "multiple digests", mutation: "duplicate"},
		{name: "verdict outside its step", mutation: "early"},
		{name: "main changed", mutation: "main"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			steps := []any{}
			for i, name := range []string{"Require the confirmed first attempt on main", "Check out the reviewed revision",
				"Require current main", "Compile the snapshot verifier", "Install the verified Kubernetes client", "Compare two stopped replicas"} {
				step := object{"name": name, "number": i + 1, "status": "completed", "conclusion": "success",
					"started_at": "2026-12-14T05:10:00Z", "completed_at": "2026-12-14T05:10:10Z"}
				if trial.mutation == "skip" && i == 2 {
					step["conclusion"] = "skipped"
				}
				steps = append(steps, step)
			}
			workflow := object{"id": 12345, "status": "completed", "conclusion": "success", "head_sha": source,
				"head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1, "path": historicalRootWorkflow}
			if trial.mutation == "second attempt" {
				workflow["run_attempt"] = 2
			}
			if trial.mutation == "workflow" {
				workflow["path"] = ".github/workflows/prepare-longhorn-v2-node.yaml"
			}
			producer := object{"sha": source, "commit": object{"verification": object{"verified": trial.mutation != "signature", "reason": "valid"}}}
			comparison := object{"id": 67890, "run_id": 12345, "run_attempt": 1, "head_sha": source,
				"name": "Compare retained snapshot replicas", "status": "completed", "conclusion": "success", "steps": steps}
			if trial.mutation == "job run" {
				comparison["run_id"] = 54321
			}
			results := object{"total_count": 1, "jobs": []any{comparison}}
			if trial.mutation == "count" {
				results["total_count"] = 2
			}
			logs := stamp + verdict + "\n"
			if trial.mutation == "duplicate" {
				logs += stamp + verdict + "\n"
			}
			if trial.mutation == "early" {
				logs = "2026-12-14T05:09:59.999Z " + verdict + "\n"
			}
			c := client{run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
				switch {
				case program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/actions/runs/" + run}):
					return json.Marshal(workflow)
				case program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/commits/" + source}):
					return json.Marshal(producer)
				case program == "git" && slices.Equal(args, []string{"rev-list", "--first-parent", current}):
					if trial.mutation == "ancestry" {
						return []byte(current + "\n"), nil
					}
					return []byte(current + "\n" + source + "\n"), nil
				case program == "git" && len(args) > 6 && slices.Equal(args[:6], []string{"diff", "--quiet", "--no-ext-diff", source, current, "--"}):
					if !slices.Contains(args[6:], historicalRootWorkflow) || !slices.Contains(args[6:], "scripts/migrate-longhorn-v2/historical_root_proof.go") {
						t.Fatal("proof workflow and its pinned configuration are not covered by the source comparison")
					}
					if trial.mutation == "changed path" {
						return nil, errors.New("proof workflow changed")
					}
					return nil, nil
				case program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/actions/runs/" + run + "/attempts/1/jobs?per_page=100"}):
					return json.Marshal(results)
				case program == "gh" && slices.Equal(args, []string{"api", "--allow-escape-sequences", "repos/devantler-tech/platform/actions/jobs/" + job + "/logs"}):
					return []byte(logs), nil
				case program == "git" && slices.Equal(args, []string{"ls-remote", "--exit-code", "https://github.com/devantler-tech/platform.git", "refs/heads/main"}):
					if trial.mutation == "main" {
						return []byte(source + "\trefs/heads/main\n"), nil
					}
					return []byte(current + "\trefs/heads/main\n"), nil
				default:
					t.Fatalf("unexpected proof command: %s %v", program, args)
					return nil, errors.New("unexpected proof request")
				}
			}}
			got, err := readHistoricalRootArchiveProof(t.Context(), c, current, run, source)
			if trial.wantBinding {
				want := historicalRootArchiveProof{Run: run, Source: source, Job: job, Digest: digest,
					Binding: historicalCommitment(historicalRootLookup, historicalRootPlan, run, source, job, digest)}
				if err != nil || got != want {
					t.Fatalf("proof = %+v, err = %v", got, err)
				}
			} else if err == nil || got != (historicalRootArchiveProof{}) {
				t.Fatalf("unverified proof = %+v, err = %v", got, err)
			}
		})
	}
}

func TestHistoricalRootProofDigestRefusesUnqualifiedVerdict(t *testing.T) {
	step := historicalRootJobStep{
		StartedAt:   time.Date(2026, 12, 14, 5, 10, 0, 0, time.UTC),
		CompletedAt: time.Date(2026, 12, 14, 5, 10, 10, 0, time.UTC),
	}
	digest := strings.Repeat("a", 64)
	const seconds = "2026-12-14T05:10:10.999Z "
	line := historicalRootDigestMarker + "VERIFIED bytes=2147483648 copies=2 sha256=" + digest + " writes=0"
	if got, err := readHistoricalRootProofDigest([]byte(seconds+line+"\r\n"), step); err != nil || got != digest {
		t.Fatalf("timestamped digest = %q, err = %v", got, err)
	}
	for _, corrupt := range []string{
		line,
		seconds + strings.Replace(line, "copies=2", "copies=1", 1),
		seconds + strings.Replace(line, "writes=0", "writes=1", 1),
		"2026-12-14T05:10:11Z " + line,
		seconds + line + "\n" + seconds + historicalRootDigestMarker + "UNVERIFIED",
	} {
		if got, err := readHistoricalRootProofDigest([]byte(corrupt), step); err == nil || got != "" {
			t.Fatalf("accepted malformed digest %q, err = %v", got, err)
		}
	}
}
