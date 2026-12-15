package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

const (
	actualBudgetResidualFixtureRun   = "401"
	actualBudgetResidualFixtureOwner = "301"
	actualBudgetResidualFixtureUID   = "9252af46-a1dd-46d4-b5ae-335b573e8b44"
	actualBudgetResidualRejectedUID  = "7a5317de-7eed-426d-91da-ca88bb3fa8f3"
)

func actualBudgetResidualTestLog(operation string, fields ...string) string {
	confirmation := strings.Join(append([]string{operation, "201", strings.Repeat("b", 40), strings.Repeat("d", 64)}, fields...), ":")
	return "2026-11-30T03:47:01.0Z   LONGHORN_V2_OPERATION: " + operation + "\n" +
		"2026-11-30T03:47:01.0Z   LONGHORN_V2_CONFIRM: " + confirmation + "\n" +
		"2026-11-30T04:13:48.0Z " + actualBudgetResidualFailureLine + "\n"
}

func TestActualBudgetResidualHistoryBindsTheNamespaceOwner(t *testing.T) {
	failedSource, ownerSource := strings.Repeat("a", 40), strings.Repeat("c", 40)
	prior := []string{actualBudgetResidualFixtureOwner, ownerSource, actualBudgetResidualFixtureUID}
	rejected := []string{"302", ownerSource, actualBudgetResidualRejectedUID, "f07d3757-83bf-43c5-9d51-97ebdb3ef01f"}
	newScope := actualBudgetPriorRestore{run: actualBudgetResidualFixtureRun, source: failedSource}
	resumedScope := actualBudgetPriorRestore{run: actualBudgetResidualFixtureOwner, source: ownerSource, namespaceUID: actualBudgetResidualFixtureUID}
	for _, test := range []struct {
		name, log string
		want      actualBudgetPriorRestore
	}{
		{"original restore", actualBudgetResidualTestLog(actualBudgetRestoreOperation), newScope},
		{"retry creates a new namespace", actualBudgetResidualTestLog(actualBudgetRestoreRetry, rejected...), newScope},
		{"resume uses its original preparation", actualBudgetResidualTestLog(actualBudgetRestoreResume, prior...), resumedScope},
		{"resume with a separate rejected restore", actualBudgetResidualTestLog(actualBudgetRestoreResume, append(prior, rejected...)...), resumedScope},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := actualBudgetResidualOwner([]byte(test.log), actualBudgetResidualFixtureRun, failedSource)
			if err != nil || got != test.want {
				t.Fatalf("scope = %+v, err = %v, want %+v", got, err, test.want)
			}
		})
	}
}

func TestActualBudgetResidualHistoryRejectsAmbiguousOrSuccessfulRuns(t *testing.T) {
	source := strings.Repeat("a", 40)
	log := actualBudgetResidualTestLog(actualBudgetRestoreOperation)
	timestamp := "2026-11-30T04:13:48.0Z "
	for _, test := range []struct{ name, raw string }{
		{"missing confirmation", strings.SplitN(log, "\n", 2)[0] + "\n" + timestamp + actualBudgetResidualFailureLine},
		{"arbitrary failure", strings.Replace(log, actualBudgetResidualFailureLine, "workflow cancelled", 1)},
		{"conflicting operations", log + timestamp + "LONGHORN_V2_OPERATION: " + actualBudgetRestoreResume},
		{"conflicting confirmations", log + timestamp + "LONGHORN_V2_CONFIRM: " + actualBudgetRestoreOperation + ":bad"},
		{"duplicate failure", log + timestamp + actualBudgetResidualFailureLine},
		{"completed restore", log + timestamp + "ACTUAL_BUDGET_V2_RESTORE=VERIFIED"},
		{"verified contents", log + timestamp + "ACTUAL_BUDGET_RESTORED_CONTENT=VERIFIED"},
		{"resume without a namespace UID", actualBudgetResidualTestLog(actualBudgetRestoreResume, actualBudgetResidualFixtureOwner, source)},
		{"resume names its own run", actualBudgetResidualTestLog(actualBudgetRestoreResume, actualBudgetResidualFixtureRun, source, actualBudgetResidualFixtureUID)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := actualBudgetResidualOwner([]byte(test.raw), actualBudgetResidualFixtureRun, source); err == nil {
				t.Fatal("invalid recovery history was accepted")
			}
		})
	}
}

func TestActualBudgetResidualResumeVerifiesTheOriginalFailedAttempt(t *testing.T) {
	failedSource, ownerSource := strings.Repeat("a", 40), strings.Repeat("c", 40)
	owner := actualBudgetPriorRestore{run: actualBudgetResidualFixtureOwner, source: ownerSource, namespaceUID: actualBudgetResidualFixtureUID}
	for _, test := range []struct {
		name, ownerConclusion string
		escapeFlag, helpError bool
		ok                    bool
	}{
		{name: "original failure with the current CLI", ownerConclusion: "failure", escapeFlag: true, ok: true},
		{name: "original failure with an older CLI", ownerConclusion: "failure", ok: true},
		{name: "successful owner cannot be a failed preparation", ownerConclusion: "success", escapeFlag: true},
		{name: "unavailable CLI capability check", ownerConclusion: "failure", helpError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const root = "repos/devantler-tech/platform/actions/"
			ownerReads := 0
			c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if input != nil || !actualBudgetResidualReadAllowed(program, args...) {
					t.Fatalf("unexpected command %s %v", program, args)
				}
				path := args[len(args)-1]
				switch path {
				case "--help":
					if test.helpError {
						return nil, fmt.Errorf("GitHub CLI help failed")
					}
					if test.escapeFlag {
						return []byte("Options:\n  --allow-escape-sequences   Allow printing terminal escape sequences\n"), nil
					}
					return []byte("Usage: gh api <endpoint>\n"), nil
				case root + "runs/" + actualBudgetResidualFixtureRun, root + "runs/" + actualBudgetResidualFixtureRun + "/attempts/1":
					return actualBudgetResidualAttemptFixture(actualBudgetResidualFixtureRun, failedSource, "failure"), nil
				case root + "runs/" + owner.run, root + "runs/" + owner.run + "/attempts/1":
					ownerReads++
					return actualBudgetResidualAttemptFixture(owner.run, owner.source, test.ownerConclusion), nil
				case root + "runs/" + actualBudgetResidualFixtureRun + "/attempts/1/jobs?per_page=100":
					return []byte("{\"total_count\":1,\"jobs\":[{\"id\":501,\"name\":\"Run the selected guarded migration step\",\"status\":\"completed\",\"conclusion\":\"failure\",\"steps\":[{\"name\":\"Run the confirmed migration preparation\",\"status\":\"completed\",\"conclusion\":\"failure\"}]}]}"), nil
				case root + "jobs/501/logs":
					if test.helpError || (len(args) == 3) != test.escapeFlag {
						t.Fatalf("unexpected job log command %v", args)
					}
					return []byte(actualBudgetResidualTestLog(actualBudgetRestoreResume, owner.run, owner.source, owner.namespaceUID)), nil
				default:
					t.Fatalf("unexpected endpoint %q", path)
					return nil, nil
				}
			}}
			got, err := readActualBudgetResidualFailure(t.Context(), c, actualBudgetResidualFixtureRun, failedSource)
			if test.helpError {
				if err == nil || ownerReads != 0 {
					t.Fatalf("expected rejection before reading an owner attempt: reads = %d, err = %v", ownerReads, err)
				}
				return
			}
			if !test.ok {
				if err == nil || ownerReads != 1 {
					t.Fatalf("expected rejection after owner lookup, owner reads = %d, err = %v", ownerReads, err)
				}
				return
			}
			if err != nil || got.Owner != owner || got.Job != "501" || !retentionDigest.MatchString(got.LogDigest) || ownerReads != 2 {
				t.Fatalf("proof = %+v, owner reads = %d, err = %v", got, ownerReads, err)
			}
		})
	}
}

func actualBudgetResidualAttemptFixture(run, source, conclusion string) []byte {
	return []byte(fmt.Sprintf("{\"id\":%s,\"status\":\"completed\",\"conclusion\":%q,\"head_sha\":%q,\"head_branch\":\"main\",\"event\":\"workflow_dispatch\",\"run_attempt\":1,\"path\":\".github/workflows/prepare-longhorn-v2-node.yaml\"}", run, conclusion, source))
}

func TestActualBudgetResidualNamespaceRequiresTheConfirmedOwnerUID(t *testing.T) {
	owner := actualBudgetPriorRestore{run: actualBudgetResidualFixtureOwner, source: strings.Repeat("c", 40), namespaceUID: actualBudgetResidualFixtureUID}
	ns := object{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": object{
			"name": actualBudgetRestorePrefix + owner.run, "uid": owner.namespaceUID, "resourceVersion": "81",
			"labels": object{"storage.platform.devantler.tech/recovery-run": owner.run,
				"velero.io/exclude-from-backup": "true", "pod-security.kubernetes.io/enforce": "restricted"},
			"annotations": object{"storage.platform.devantler.tech/recovery-source": owner.source},
		},
		"status": object{"phase": "Active"},
	}
	if !actualBudgetResidualNamespaceMatches(ns, owner) {
		t.Fatal("the confirmed initial namespace was refused")
	}
	valueObject(ns, "metadata")["uid"] = actualBudgetResidualRejectedUID
	if actualBudgetResidualNamespaceMatches(ns, owner) {
		t.Fatal("a replacement namespace with the same name was accepted")
	}
}
