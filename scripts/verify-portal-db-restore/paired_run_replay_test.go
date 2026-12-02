package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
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

func pairedReplayLauncherFixture(t *testing.T, fault string) (*pairedReplayEvidenceFixture, pairedReplayLaunch, *[]string) {
	t.Helper()
	f := newPairedReplayEvidenceFixture(t)
	launch := pairedReplayLaunch{Binding: f.proof.Binding, Image: f.proof.Image, JournalScope: f.proof.JournalScope, JournalAccount: strings.Repeat("a", 32)}
	var writes []string
	if fault == "wrong journal account" {
		launch.JournalAccount = "arbitrary.invalid"
	}
	if fault == "wrong receipt" {
		f.log = "unexpected replay result\n"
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
			return json.Marshal(resource)
		case "Job":
			if len(writes) != 4 || name != pairedReplayJobName || !reflect.DeepEqual(resource["spec"], normalizePairedFixture(t, f.job)["spec"]) {
				t.Fatalf("replay job started without its scoped policies")
			}
			installed, err := json.Marshal(f.job)
			switch fault {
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
