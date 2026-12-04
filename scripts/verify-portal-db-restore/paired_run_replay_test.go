package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestRunPairedReplayCreatesOneJobAndVerifiesItsReceipt(t *testing.T) {
	f, launch, writes := pairedReplayLauncherFixture(t, "")
	result, err := f.client.runPairedReplay(fixturePairedRun, launch)
	want := []string{"removal-replay-egress", "removal-replay-portal", "removal-replay-identity", pairedReplayJobName}
	if err != nil || result.Receipt != f.digest || result.Job != f.proof.Job || f.logsRead != 1 || !reflect.DeepEqual(*writes, want) {
		t.Fatalf("the run did not verify its own replay: %+v, %v, %v", result, err, *writes)
	}
}

func TestRunPairedReplayFailsClosedOnChangedResources(t *testing.T) {
	for _, test := range []struct {
		fault  string
		writes int
		logs   int
	}{
		{fault: "wrong journal account"},
		{fault: "different valid journal account"},
		{fault: "different journal scope"},
		{fault: "foreign replay projection"},
		{fault: "changed replay data"},
		{fault: "unexpected projected file"},
		{fault: "replaced replay projection before job", writes: 3},
		{fault: "replaced replay projection during job", writes: 4},
		{fault: "policy collision", writes: 1},
		{fault: "policy drift on admission", writes: 1},
		{fault: "route drift before job", writes: 3},
		{fault: "job failed", writes: 4},
		{fault: "job replaced", writes: 4},
		{fault: "wrong receipt", writes: 4, logs: 1},
	} {
		t.Run(test.fault, func(t *testing.T) {
			f, launch, writes := pairedReplayLauncherFixture(t, test.fault)
			result, err := f.client.runPairedReplay(fixturePairedRun, launch)
			if !errors.Is(err, errRefused) || result != (pairedReplayResult{}) || len(*writes) != test.writes || f.logsRead != test.logs {
				t.Fatalf("unexpected replay result: %v, %v, %d log reads", err, *writes, f.logsRead)
			}
		})
	}
}

func TestRunPairedFixtureReplayChecksHeldInventoryAtReplayBoundaries(t *testing.T) {
	for _, test := range []struct {
		fault  string
		writes int
		logs   int
	}{
		{writes: 4, logs: 1}, {fault: "missing probe UID"}, {fault: "replaced probe policy"},
		{fault: "extra policy before replay"}, {fault: "extra policy before job", writes: 3},
		{fault: "extra policy during job", writes: 4}, {fault: "extra policy after receipt", writes: 4, logs: 1},
	} {
		t.Run(test.fault, func(t *testing.T) {
			f, launch, writes := pairedReplayLauncherFixture(t, "")
			probeUID := brokerTestUID(55)
			base := pairedFixtureHeldPolicyPlan(fixturePairedRun, fixturePairedNamespace)
			base = append(base, pairedFixtureEntryProbePlan(fixturePairedRun)[1])
			for i, plan := range base {
				meta := plan["metadata"].(object)
				meta["uid"], meta["generation"] = brokerTestUID(60+i), 1
				if str(plan, "metadata", "name") == isolationPolicy {
					meta["uid"], meta["generation"] = launch.Binding.Policy.UID, launch.Binding.Policy.Generation
				}
			}
			probe := base[len(base)-1]
			probe["metadata"].(object)["uid"] = probeUID
			if test.fault == "replaced probe policy" {
				probe["metadata"].(object)["uid"] = brokerTestUID(54)
			}
			if test.fault == "missing probe UID" {
				probeUID = ""
			}
			generated := generatedFixtureTestPolicies(t, launch.Binding)
			var replayPolicies []object
			observe := f.client.command
			f.client.command = func(ctx context.Context, args []string, input []byte) ([]byte, error) {
				switch {
				case slices.Equal(args[3:], []string{"--namespace", fixturePairedNamespace, "get", "networkpolicies.networking.k8s.io", "-o", "json"}):
					return json.Marshal(object{"items": generated[3:]})
				case slices.Equal(args[3:], []string{"--namespace", fixturePairedNamespace, "get", "ciliumnetworkpolicies.cilium.io", "-o", "json"}):
					live := append(slices.Clone(base), generated[:3]...)
					live = append(live, replayPolicies...)
					if test.writes == len(*writes) && test.logs == f.logsRead && strings.HasPrefix(test.fault, "extra policy") {
						live = append(live, object{"metadata": object{"name": "unplanned"}})
					}
					return json.Marshal(object{"items": live})
				}
				raw, err := observe(ctx, args, input)
				if err != nil || !slices.Equal(args[3:], []string{"create", "-f", "-", "-o", "json"}) {
					return raw, err
				}
				var resource object
				if err := json.Unmarshal(raw, &resource); err != nil {
					t.Fatal(err)
				}
				if str(resource, "kind") == "CiliumNetworkPolicy" {
					meta := resource["metadata"].(object)
					meta["uid"], meta["generation"] = brokerTestUID(50+len(replayPolicies)), 1
					replayPolicies = append(replayPolicies, resource)
				}
				return raw, nil
			}
			result, err := f.client.runPairedFixtureReplay(fixturePairedRun, pairedFixtureReplayLaunch{Replay: launch, ProbePolicyUID: probeUID})
			var want pairedReplayResult
			if test.fault == "" {
				want = pairedReplayResult{Job: f.proof.Job, Receipt: f.digest}
			}
			if (err == nil) != (test.fault == "") || result != want || len(*writes) != test.writes || f.logsRead != test.logs {
				t.Fatalf("unexpected replay result: %+v, %v, %v", result, err, *writes)
			}
		})
	}
}

func pairedReplayLauncherFixture(t *testing.T, fault string) (*pairedReplayEvidenceFixture, pairedReplayLaunch, *[]string) {
	t.Helper()
	f := newPairedReplayEvidenceFixture(t)
	launch := pairedReplayLaunch{
		Binding: f.proof.Binding, Image: f.proof.Image, JournalScope: f.proof.JournalScope, JournalAccount: strings.Repeat("a", 32),
		Inputs: f.proof.Inputs,
	}
	secret := f.resources["secrets/customer-removal-replay"]
	var writes []string
	if fault == "wrong journal account" {
		launch.JournalAccount = "arbitrary.invalid"
	}
	if fault == "different valid journal account" {
		launch.JournalAccount = strings.Repeat("c", 32)
	}
	if fault == "different journal scope" {
		launch.JournalScope = strings.Repeat("c", 64)
	}
	if fault == "wrong receipt" {
		f.log = "unexpected replay result\n"
	}
	if fault == "foreign replay projection" {
		value(secret, "metadata", "ownerReferences").([]any)[0].(object)["uid"] = "10000000-0000-4000-8000-000000000099"
	}
	if fault == "changed replay data" {
		secret["data"].(object)["journal.json"] = "cmVwbGFjZWQtam91cm5hbA=="
	}
	if fault == "unexpected projected file" {
		data := secret["data"].(object)
		data["other.json"] = data["journal.json"]
		delete(data, "journal.json")
		encoded, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		launch.Inputs.SHA256 = pairedPolicyDigest(encoded)
	}
	observe := f.client.command
	f.client.command = func(ctx context.Context, args []string, input []byte) ([]byte, error) {
		if !reflect.DeepEqual(args[3:], []string{"create", "-f", "-", "-o", "json"}) {
			return observe(ctx, args, input)
		}
		var resource object
		if json.Unmarshal(input, &resource) != nil {
			t.Fatal("invalid created resource")
		}
		name := str(resource, "metadata", "name")
		if str(resource, "metadata", "namespace") != fixturePairedNamespace {
			t.Fatal("create outside the held namespace")
		}
		writes = append(writes, name)
		switch str(resource, "kind") {
		case "CiliumNetworkPolicy":
			if fault == "policy collision" {
				return nil, errRefused
			}
			if fault == "policy drift on admission" {
				resource["spec"].(object)["egress"] = []any{}
			}
			if fault == "route drift before job" && len(writes) == 3 {
				f.resources[identityServiceKey]["metadata"].(object)["resourceVersion"] = "17"
			}
			if fault == "replaced replay projection before job" && len(writes) == 3 {
				secret["metadata"].(object)["uid"] = "10000000-0000-4000-8000-000000000099"
			}
			return json.Marshal(resource)
		case "Job":
			if len(writes) != 4 || name != pairedReplayJobName || !reflect.DeepEqual(resource["spec"], normalizePairedFixture(t, f.job)["spec"]) {
				t.Fatalf("replay job started without its scoped policies")
			}
			installed, err := json.Marshal(f.job)
			switch fault {
			case "replaced replay projection during job":
				secret["metadata"].(object)["uid"] = "10000000-0000-4000-8000-000000000099"
			case "job replaced":
				f.job["metadata"].(object)["uid"] = "10000000-0000-4000-8000-000000000009"
			case "job failed":
				f.job["status"] = object{"failed": 1, "conditions": []any{object{"type": "Failed", "status": "True"}}}
			}
			return installed, err
		default:
			t.Fatalf("unexpected replay resource: %q", name)
			return nil, errRefused
		}
	}
	return f, launch, &writes
}

func normalizePairedFixture(t *testing.T, fixture object) object {
	t.Helper()
	raw, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var normalized object
	if err := json.Unmarshal(raw, &normalized); err != nil {
		t.Fatal(err)
	}
	return normalized
}
