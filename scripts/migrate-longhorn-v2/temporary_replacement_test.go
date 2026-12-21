package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	replacementLost     = "autoscale-longhorn-v1-4000000000000001"
	replacementSurvivor = "autoscale-longhorn-v1-5000000000000002"
	replacementRetained = "autoscale-longhorn-v2-1000000000000003"
	replacementNew      = "autoscale-longhorn-v1-f00000000000004"
	replacementConfirm  = "replace-lost-longhorn-v2-member:" + replacementLost + ":" + replacementNew
)

func replacementBindingFixture(selection, name string, ordinal int) temporaryV2Binding {
	return temporaryV2Binding{Selection: selection, Name: name, NodeUID: fmt.Sprintf("node-uid-%d", ordinal),
		ProviderID: fmt.Sprintf("hcloud://%d", 100+ordinal), MachineUUID: fmt.Sprintf("hardware-%d", ordinal),
		BootID: fmt.Sprintf("12345678-1234-4234-8234-%012x", ordinal), OSImage: "Talos fixture",
		LonghornUID: fmt.Sprintf("longhorn-uid-%d", ordinal), EphemeralUUID: fmt.Sprintf("ephemeral-%d", ordinal),
		RawPartitionUUID: fmt.Sprintf("12345678-1234-4234-8234-%012x", 100+ordinal),
		PreparationUID:   fmt.Sprintf("12345678-1234-4234-8234-%012x", 200+ordinal)}
}

func replacementRecordFixture() temporaryActivationRecord {
	return temporaryActivationRecord{Version: 1, Source: strings.Repeat("1", 40), OwnerRun: "100", Completed: true,
		Targets: map[string]temporaryV2Binding{
			"temporary-v1-1": replacementBindingFixture("temporary-v1-1", replacementLost, 1),
			"temporary-v1-2": replacementBindingFixture("temporary-v1-2", replacementSurvivor, 2),
			"temporary-v2-1": replacementBindingFixture("temporary-v2-1", replacementRetained, 3),
		}}
}

// recordedReplacementFixture is the activation receipt after a run recorded
// the replacement and before or after it finished.
func recordedReplacementFixture() temporaryActivationRecord {
	r := replacementRecordFixture()
	lost := r.Targets["temporary-v1-1"]
	next := replacementBindingFixture("temporary-v1-1", replacementNew, 4)
	next.Preparation = "longhorn-v2-prepare-temporary-v1-1-f00000000000004"
	r.Targets = maps.Clone(r.Targets)
	r.Targets["temporary-v1-1"] = next
	r.Replaced = []temporaryActivationReplacement{{Lost: lost, Replacement: replacementNew, Source: r.Source, OwnerRun: r.OwnerRun}}
	r.Version, r.Source, r.OwnerRun = 2, strings.Repeat("a", 40), "300"
	return r
}

// replacementKube serves exact reads only; any other command is refused.
type replacementKube map[string]object

func (k replacementKube) run(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
	if program != "kubectl" || len(args) < 6 || args[0] != "--context=fixture" || args[2] != "get" || args[5] != "--output=json" {
		return nil, fmt.Errorf("unexpected command %s %v", program, args)
	}
	if o := k[args[3]+"/"+args[4]]; o != nil {
		return json.Marshal(o)
	}
	if slices.Contains(args, "--ignore-not-found") {
		return nil, nil
	}
	return nil, errors.New("not found")
}

func (k replacementKube) activation(t *testing.T, record temporaryActivationRecord) {
	t.Helper()
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	cm := resource(temporaryActivationJournal)
	cm["metadata"].(object)["namespace"] = "longhorn-system"
	cm["data"] = object{"record": string(data)}
	k["configmap/"+temporaryActivationJournal] = cm
}

func replacementFixture(t *testing.T, record temporaryActivationRecord, lost, replacement string) (temporaryReplacement, replacementKube) {
	t.Helper()
	kube := replacementKube{}
	kube.activation(t, record)
	a := temporaryV2Activation{c: client{context: "fixture", run: kube.run}, source: strings.Repeat("a", 40), owner: "456"}
	return temporaryReplacement{a: a, lost: lost, replacement: replacement, token: "token", transport: providerReply(http.StatusNotFound, `{"error":{"code":"not_found"}}`)}, kube
}

func providerReply(status int, body string) http.RoundTripper {
	return openBaoProviderTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewBufferString(body)), Header: http.Header{}}, nil
	})
}

// The dispatch names both nodes exactly and grants nothing else.
func TestTemporaryReplacementRequiresTheExactLostAndReplacementConfirmation(t *testing.T) {
	env := dispatchFixture()
	env["LONGHORN_V2_OPERATION"], env["LONGHORN_V2_NODE"], env["LONGHORN_V2_CONFIRM"] = replaceLostTemporaryMemberOperation, "", replacementConfirm
	getenv := func(key string) string { return env[key] }
	lost, replacement, err := authorizeTemporaryReplacement(getenv)
	if err != nil || lost != replacementLost || replacement != replacementNew {
		t.Fatal("the exact replacement confirmation was refused:", err)
	}
	for key, value := range map[string]string{
		"LONGHORN_V2_CONFIRM":   "replace-lost-longhorn-v2-member:" + replacementLost + ":" + replacementLost,
		"LONGHORN_V2_NODE":      "temporary-v1-1",
		"LONGHORN_V2_DATABASE":  "coroot-db",
		"GITHUB_RUN_ATTEMPT":    "2",
		"GITHUB_REF":            "refs/heads/topic",
		"LONGHORN_V2_OPERATION": "register-temporary-v2-storage",
	} {
		t.Run(key, func(t *testing.T) {
			old := env[key]
			env[key] = value
			defer func() { env[key] = old }()
			if _, _, err := authorizeTemporaryReplacement(getenv); err == nil {
				t.Fatal("a differently confirmed replacement was accepted")
			}
		})
	}
	for _, confirmation := range []string{
		"replace-lost-longhorn-v2-member:" + replacementRetained + ":" + replacementNew,
		"replace-lost-longhorn-v2-member:" + replacementLost + ":autoscale-longhorn-v1-10123456789abcdef",
		"replace-lost-longhorn-v2-member:" + replacementLost + ":prod-worker-1",
		"replace-lost-longhorn-v2-member:" + replacementLost,
		replacementConfirm + "\n",
	} {
		env["LONGHORN_V2_CONFIRM"] = confirmation
		if _, _, err := authorizeTemporaryReplacement(getenv); err == nil {
			t.Fatalf("confirmation %q was accepted", confirmation)
		}
	}
	env["LONGHORN_V2_CONFIRM"] = replacementConfirm
	if authorizeTemporaryActivation(getenv) == nil || authorizeHostReboot(getenv, "prod-worker-1") == nil {
		t.Fatal("a replacement confirmation authorized another operation")
	}
}

// Execute the workflow gate itself, so the case branch accepts exactly this form.
func TestTemporaryReplacementWorkflowGateAcceptsOnlyTheExactForm(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/prepare-longhorn-v2-node.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			WorkflowDispatch struct {
				Inputs map[string]struct{ Options []string }
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
		Jobs map[string]struct {
			Steps []struct {
				Name, If, Run string
				Env           map[string]string
			}
		}
	}
	if yaml.Unmarshal(data, &workflow) != nil {
		t.Fatal("invalid workflow")
	}
	if !slices.Contains(workflow.On.WorkflowDispatch.Inputs["operation"].Options, replaceLostTemporaryMemberOperation) {
		t.Fatal("the replacement operation is not dispatchable")
	}
	dedicated := 0
	for _, step := range workflow.Jobs["prepare"].Steps {
		if strings.Contains(step.If, "'"+replaceLostTemporaryMemberOperation+"'") && strings.Contains(step.Run, "go run ./scripts/migrate-longhorn-v2") {
			if !strings.Contains(step.If, "== '"+replaceLostTemporaryMemberOperation+"'") || step.Env["HCLOUD_TOKEN"] != "${{ secrets.HCLOUD_TOKEN }}" {
				if !strings.Contains(step.If, "!= '"+replaceLostTemporaryMemberOperation+"'") {
					t.Fatal("the replacement runs without its provider read or in a shared step")
				}
				continue
			}
			dedicated++
		}
	}
	if dedicated != 1 {
		t.Fatalf("the replacement must run in exactly one dedicated step, found %d", dedicated)
	}
	for confirmation, accepted := range map[string]bool{
		replacementConfirm: true,
		"replace-lost-longhorn-v2-member:" + replacementLost + ":" + replacementLost:      false,
		"replace-lost-longhorn-v2-member:" + replacementRetained + ":" + replacementNew:   false,
		"replace-lost-longhorn-v2-member:" + replacementNew + ":" + replacementLost + "0": false,
		"register-longhorn-v2-temporary-storage":                                          false,
	} {
		for _, node := range []string{"", "temporary-v1-1"} {
			cmd := exec.CommandContext(t.Context(), "bash", "-c", workflow.Jobs["prepare"].Steps[0].Run)
			cmd.Env = append(os.Environ(), "DISPATCH_REF=refs/heads/main", "GITHUB_RUN_ATTEMPT=1", "LONGHORN_V2_OPERATION="+replaceLostTemporaryMemberOperation,
				"LONGHORN_V2_NODE="+node, "LONGHORN_V2_DATABASE=", "LONGHORN_V2_CONFIRM="+confirmation)
			err = cmd.Run()
			var rejected *exec.ExitError
			if accepted && node == "" && err != nil || (!accepted || node != "") && (!errors.As(err, &rejected) || rejected.ExitCode() != 1) {
				t.Fatalf("confirmation %q with node %q: %v", confirmation, node, err)
			}
		}
	}
}

// The receipt decides which member is lost and which run continues it.
func TestTemporaryReplacementPlansOnlyARecordedMemberOrItsOwnRecordedReplacement(t *testing.T) {
	r, _ := replacementFixture(t, replacementRecordFixture(), replacementLost, replacementNew)
	plan, err := r.plan(t.Context())
	if err != nil || plan.recorded || plan.selection != "temporary-v1-1" || plan.lost.Name != replacementLost ||
		!slices.Equal(plan.survivorNames(), []string{replacementSurvivor, replacementRetained}) ||
		plan.journal != "longhorn-v2-prepare-temporary-v1-1-f00000000000004" {
		t.Fatalf("a recorded loss was not planned: %+v %v", plan, err)
	}
	if got := plan.assignment(replacementNew); got["temporary-v1-1"] != replacementNew || got["temporary-v1-2"] != replacementSurvivor || got["temporary-v2-1"] != replacementRetained {
		t.Fatalf("the replacement did not inherit the lost selection: %v", got)
	}
	r, _ = replacementFixture(t, recordedReplacementFixture(), replacementLost, replacementNew)
	if plan, err = r.plan(t.Context()); err != nil || !plan.recorded || plan.lost.Name != replacementLost || plan.lost.PreparationUID != replacementRecordFixture().Targets["temporary-v1-1"].PreparationUID {
		t.Fatalf("a recorded replacement did not resume from its history: %+v %v", plan, err)
	}
	incomplete := replacementRecordFixture()
	incomplete.Completed = false
	for name, c := range map[string]struct {
		record            temporaryActivationRecord
		lost, replacement string
	}{
		"retained V2 member":             {replacementRecordFixture(), replacementRetained, replacementNew},
		"unrecorded lost node":           {replacementRecordFixture(), "autoscale-longhorn-v1-abc", replacementNew},
		"replacement is a survivor":      {replacementRecordFixture(), replacementLost, replacementSurvivor},
		"same node":                      {replacementRecordFixture(), replacementLost, replacementLost},
		"incomplete registration":        {incomplete, replacementLost, replacementNew},
		"another replacement recorded":   {recordedReplacementFixture(), replacementLost, "autoscale-longhorn-v1-abc"},
		"replaced member brought back":   {recordedReplacementFixture(), replacementNew, replacementLost},
		"survivor as lost after history": {recordedReplacementFixture(), replacementSurvivor, replacementLost},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := replacementFixture(t, c.record, c.lost, c.replacement)
			if _, err := r.plan(t.Context()); err == nil {
				t.Fatal("an unrecorded or ambiguous replacement was planned")
			}
		})
	}
}

// degradedFixture is three V2 volumes after one member's server was deleted:
// its replicas failed, the survivors serve every volume and V1 is intact.
func degradedFixture() inventory {
	s := evacuatedFixture()
	s.nodes = slices.DeleteFunc(s.nodes, func(n object) bool { return text(n, "metadata", "name") == "storage-1" })
	for _, lh := range s.storageNodes {
		if text(lh, "metadata", "name") == "storage-1" {
			lh["status"].(object)["conditions"] = []any{object{"type": "Ready", "status": "False"}}
		}
	}
	for _, v := range s.volumes {
		valueObject(v, "spec")["dataEngine"] = "v2"
		if text(v, "status", "state") == "attached" {
			valueObject(v, "status")["robustness"] = "degraded"
		}
	}
	for _, r := range s.replicas {
		valueObject(r, "spec")["dataEngine"] = "v2"
		if text(r, "spec", "nodeID") == "storage-1" {
			valueObject(r, "spec")["failedAt"] = "2026-12-17T17:16:00Z"
			valueObject(r, "status")["currentState"] = "error"
		}
	}
	for _, e := range s.engines {
		valueObject(e, "spec")["dataEngine"] = "v2"
		valueObject(e, "spec")["nodeID"] = "storage-2"
		delete(valueObject(e, "status", "replicaModeMap"), text(e, "spec", "volumeName")+"-replica-1")
	}
	return s
}

var degradedSurvivors = []string{"storage-2", "storage-3"}

func TestExplainedDegradationAcceptsExactlyTheLostMembersCopies(t *testing.T) {
	if err := verifyExplainedDegradation(degradedFixture(), "storage-1", degradedSurvivors, ""); err != nil {
		t.Fatal(err)
	}
	// Removing the lost member's records leaves the same explained state.
	s := degradedFixture()
	s.replicas = slices.DeleteFunc(s.replicas, func(r object) bool { return text(r, "spec", "nodeID") == "storage-1" })
	if err := verifyExplainedDegradation(s, "storage-1", degradedSurvivors, ""); err != nil {
		t.Fatal(err)
	}
	// After registration a rebuild onto the replacement is explained too.
	s = degradedFixture()
	rebuild := resource("active-replica-4")
	rebuild["spec"] = object{"volumeName": "active", "engineName": "active-engine", "dataEngine": "v2", "active": true, "nodeID": "replacement", "healthyAt": "", "failedAt": ""}
	rebuild["status"] = object{"currentState": "starting"}
	s.replicas = append(s.replicas, rebuild)
	if err := verifyExplainedDegradation(s, "storage-1", degradedSurvivors, "replacement"); err != nil {
		t.Fatal(err)
	}
	if verifyExplainedDegradation(s, "storage-1", degradedSurvivors, "") == nil {
		t.Fatal("a copy on the unregistered replacement was accepted")
	}
}

// A third copy counts only on the replacement, never on another worker.
func TestRestoredCopiesMustSitOnTheRecordedMembers(t *testing.T) {
	s := evacuatedFixture()
	for _, objects := range [][]object{s.volumes, s.replicas, s.engines} {
		for _, o := range objects {
			valueObject(o, "spec")["dataEngine"] = "v2"
		}
	}
	if err := verifyRedundancy(s); err != nil {
		t.Fatal(err)
	}
	if err := verifyMembersHoldCopies(s, []string{"storage-1", "storage-2", "storage-3"}); err != nil {
		t.Fatal(err)
	}
	if verifyMembersHoldCopies(s, []string{"replacement", "storage-2", "storage-3"}) == nil {
		t.Fatal("three healthy copies were accepted without one on the replacement")
	}
}

// Only the lost member's own records that are already being deleted are left
// out, so a resumed run can wait for their removal.
func TestTerminatingLostRecordsDoNotBlockAResumedCleanup(t *testing.T) {
	s := degradedFixture()
	deleting := func(o object) { o["metadata"].(object)["deletionTimestamp"] = "2026-12-17T23:00:00Z" }
	for _, r := range s.replicas {
		if text(r, "spec", "nodeID") == "storage-1" {
			deleting(r)
		}
	}
	for _, lh := range s.storageNodes {
		if text(lh, "metadata", "name") == "storage-1" {
			deleting(lh)
		}
	}
	if verifyExplainedDegradation(s, "storage-1", degradedSurvivors, "") == nil {
		t.Fatal("the fixture no longer exercises terminating records")
	}
	if err := verifyExplainedDegradation(withoutTerminatingLostRecords(s, "storage-1"), "storage-1", degradedSurvivors, ""); err != nil {
		t.Fatal("terminating lost-member records blocked a resumed cleanup:", err)
	}
	deleting(s.replicas[slices.IndexFunc(s.replicas, func(r object) bool { return text(r, "spec", "nodeID") == "storage-2" })])
	if verifyExplainedDegradation(withoutTerminatingLostRecords(s, "storage-1"), "storage-1", degradedSurvivors, "") == nil {
		t.Fatal("a terminating survivor copy was accepted")
	}
}

func TestExplainedDegradationRefusesAnyOtherLoss(t *testing.T) {
	cases := map[string]func(*inventory){
		"faulted volume": func(s *inventory) { valueObject(s.volumes[0], "status")["robustness"] = "faulted" },
		"survivor copy missing": func(s *inventory) {
			s.replicas = slices.DeleteFunc(s.replicas, func(r object) bool { return text(r, "metadata", "name") == "active-replica-3" })
		},
		"survivor copy failed": func(s *inventory) {
			valueObject(s.replicas[2], "spec")["failedAt"] = "2026-12-17T17:20:00Z"
		},
		"lost copy still running": func(s *inventory) { valueObject(s.replicas[0], "status")["currentState"] = "running" },
		"served from the lost member": func(s *inventory) {
			valueObject(s.engines[0], "spec")["nodeID"] = "storage-1"
		},
		"copy on an unexplained node": func(s *inventory) { valueObject(s.replicas[0], "spec")["nodeID"] = "target" },
		"reduced replica count": func(s *inventory) {
			valueObject(s.volumes[0], "spec")["numberOfReplicas"] = float64(2)
		},
		"degraded V1 volume": func(s *inventory) {
			valueObject(s.volumes[1], "spec")["dataEngine"] = "v1"
			for _, r := range s.replicas {
				if text(r, "spec", "volumeName") == "retained" {
					valueObject(r, "spec")["dataEngine"] = "v1"
				}
			}
			valueObject(s.engines[1], "spec")["dataEngine"] = "v1"
		},
		"unknown engine": func(s *inventory) { valueObject(s.volumes[0], "spec")["dataEngine"] = "v3" },
		"no volumes":     func(s *inventory) { s.volumes = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			s := degradedFixture()
			mutate(&s)
			if verifyExplainedDegradation(s, "storage-1", degradedSurvivors, "") == nil {
				t.Fatal("an unexplained storage state was accepted")
			}
		})
	}
	for name, survivors := range map[string][]string{"one survivor": {"storage-2"}, "lost as survivor": {"storage-1", "storage-2"}, "same survivor": {"storage-2", "storage-2"}} {
		if verifyExplainedDegradation(degradedFixture(), "storage-1", survivors, "") == nil {
			t.Fatalf("%s: an ambiguous roster was accepted", name)
		}
	}
}

// Only the provider's own not-found answer for the recorded server proves loss.
func TestProviderAbsenceAcceptsOnlyTheNativeNotFoundAnswer(t *testing.T) {
	var requested []string
	transport := openBaoProviderTransport(func(r *http.Request) (*http.Response, error) {
		requested = append(requested, r.Method+" "+r.URL.String())
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Fatal("the provider read was not authenticated")
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(bytes.NewBufferString(`{"error":{"code":"not_found"}}`)), Header: http.Header{}}, nil
	})
	if err := readProviderServerAbsent(t.Context(), transport, "token", "hcloud://101"); err != nil {
		t.Fatal(err)
	}
	// The provider's message accompanies its error code.
	described := providerReply(http.StatusNotFound, `{"error":{"code":"not_found","message":"server not found"}}`)
	if err := readProviderServerAbsent(t.Context(), described, "token", "hcloud://101"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(requested, []string{"GET https://api.hetzner.cloud/v1/servers/101"}) {
		t.Fatalf("unexpected provider requests: %v", requested)
	}
	for name, c := range map[string]struct {
		transport         http.RoundTripper
		token, providerID string
	}{
		"server present":   {providerReply(http.StatusOK, `{"server":{"id":101}}`), "token", "hcloud://101"},
		"other error code": {providerReply(http.StatusNotFound, `{"error":{"code":"unauthorized"}}`), "token", "hcloud://101"},
		"aliased code":     {providerReply(http.StatusNotFound, `{"error":{"Code":"not_found"}}`), "token", "hcloud://101"},
		"rate limited":     {providerReply(http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded"}}`), "token", "hcloud://101"},
		"no reply": {openBaoProviderTransport(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection reset")
		}), "token", "hcloud://101"},
		"no token":           {providerReply(http.StatusNotFound, `{"error":{"code":"not_found"}}`), "", "hcloud://101"},
		"foreign provider":   {providerReply(http.StatusNotFound, `{"error":{"code":"not_found"}}`), "token", "aws://101"},
		"unbounded identity": {providerReply(http.StatusNotFound, `{"error":{"code":"not_found"}}`), "token", "hcloud://0"},
	} {
		if readProviderServerAbsent(t.Context(), c.transport, c.token, c.providerID) == nil {
			t.Fatalf("%s: an uncertain provider answer proved the loss", name)
		}
	}
}

// lossFixture is the snapshot after the lost member's server was deleted.
func lossFixture() (temporaryActivationRecord, inventory) {
	record := replacementRecordFixture()
	s := inventory{}
	for _, b := range []temporaryV2Binding{record.Targets["temporary-v1-2"], record.Targets["temporary-v2-1"]} {
		n := resource(b.Name)
		n["metadata"].(object)["uid"] = b.NodeUID
		n["spec"] = object{"providerID": b.ProviderID}
		n["status"] = object{"nodeInfo": object{"systemUUID": b.MachineUUID}, "conditions": readyConditions()}
		s.nodes = append(s.nodes, n)
	}
	lost := record.Targets["temporary-v1-1"]
	lh := resource(lost.Name)
	lh["metadata"].(object)["uid"] = lost.LonghornUID
	lh["status"] = object{"conditions": []any{object{"type": "Ready", "status": "False"}}}
	s.storageNodes = []object{lh}
	failed := resource("failed-replica")
	failed["spec"] = object{"nodeID": lost.Name}
	failed["status"] = object{"currentState": "error"}
	served := resource("served-engine")
	served["spec"] = object{"nodeID": record.Targets["temporary-v1-2"].Name}
	served["status"] = object{"currentState": "running"}
	s.replicas, s.engines = []object{failed}, []object{served}
	return record, s
}

func TestLossProofRequiresAbsenceEverywhereBeforeAnyWrite(t *testing.T) {
	record, _ := lossFixture()
	prove := func(mutate func(temporaryReplacement, replacementKube, *inventory) temporaryReplacement) error {
		_, s := lossFixture()
		r, kube := replacementFixture(t, record, replacementLost, replacementNew)
		if mutate != nil {
			r = mutate(r, kube, &s)
		}
		plan, err := r.plan(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return r.proveLoss(t.Context(), plan, s)
	}
	if err := prove(nil); err != nil {
		t.Fatal(err)
	}
	if err := prove(func(r temporaryReplacement, _ replacementKube, s *inventory) temporaryReplacement {
		s.storageNodes = nil
		return r
	}); err != nil {
		t.Fatal("a removed Longhorn node blocked a resumed proof:", err)
	}
	if err := prove(func(r temporaryReplacement, _ replacementKube, s *inventory) temporaryReplacement {
		s.storageNodes[0]["metadata"].(object)["deletionTimestamp"] = "2026-12-17T23:00:00Z"
		s.replicas[0]["metadata"].(object)["deletionTimestamp"] = "2026-12-17T23:00:00Z"
		return r
	}); err != nil {
		t.Fatal("a stopped cleanup in progress blocked a resumed proof:", err)
	}
	cases := map[string]func(temporaryReplacement, replacementKube, *inventory) temporaryReplacement{
		"Kubernetes node present": func(r temporaryReplacement, kube replacementKube, _ *inventory) temporaryReplacement {
			kube["node/"+replacementLost] = resource(replacementLost)
			return r
		},
		"identity on another node": func(r temporaryReplacement, _ replacementKube, s *inventory) temporaryReplacement {
			s.nodes[0]["spec"].(object)["providerID"] = record.Targets["temporary-v1-1"].ProviderID
			return r
		},
		"server present": func(r temporaryReplacement, _ replacementKube, _ *inventory) temporaryReplacement {
			r.transport = providerReply(http.StatusOK, `{"server":{"id":101}}`)
			return r
		},
		"Longhorn node ready": func(r temporaryReplacement, _ replacementKube, s *inventory) temporaryReplacement {
			s.storageNodes[0]["status"] = object{"conditions": readyConditions()}
			return r
		},
		"Longhorn node replaced": func(r temporaryReplacement, _ replacementKube, s *inventory) temporaryReplacement {
			s.storageNodes[0]["metadata"].(object)["uid"] = "another-longhorn-node"
			return r
		},
		"engine running there": func(r temporaryReplacement, _ replacementKube, s *inventory) temporaryReplacement {
			s.engines[0]["spec"] = object{"nodeID": replacementLost}
			return r
		},
		"stopped engine still names it": func(r temporaryReplacement, _ replacementKube, s *inventory) temporaryReplacement {
			s.engines[0]["spec"] = object{"nodeID": replacementLost}
			s.engines[0]["status"] = object{"currentState": "stopped"}
			return r
		},
		"replica running": func(r temporaryReplacement, _ replacementKube, s *inventory) temporaryReplacement {
			s.replicas[0]["status"] = object{"currentState": "running"}
			return r
		},
		// A deletion in progress hides nothing from the loss proof.
		"terminating replica still running": func(r temporaryReplacement, _ replacementKube, s *inventory) temporaryReplacement {
			s.replicas[0]["metadata"].(object)["deletionTimestamp"] = "2026-12-17T23:00:00Z"
			s.replicas[0]["status"] = object{"currentState": "running"}
			return r
		},
		"terminating Longhorn node ready": func(r temporaryReplacement, _ replacementKube, s *inventory) temporaryReplacement {
			s.storageNodes[0]["metadata"].(object)["deletionTimestamp"] = "2026-12-17T23:00:00Z"
			s.storageNodes[0]["status"] = object{"conditions": readyConditions()}
			return r
		},
		"terminating Longhorn node replaced": func(r temporaryReplacement, _ replacementKube, s *inventory) temporaryReplacement {
			s.storageNodes[0]["metadata"].(object)["deletionTimestamp"] = "2026-12-17T23:00:00Z"
			s.storageNodes[0]["metadata"].(object)["uid"] = "another-longhorn-node"
			return r
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			if prove(mutate) == nil {
				t.Fatal("an unproven loss was accepted")
			}
		})
	}
}

// The replacement's own receipt supersedes the lost member's and keeps it.
func TestReplacementReceiptSupersedesTheLostMembersReceipt(t *testing.T) {
	record := recordedReplacementFixture()
	binding := record.Targets["temporary-v1-1"]
	binding.BootID = "12345678-1234-4234-8234-000000000077"
	cm := temporaryPreparedFixture(t, binding)
	cm["metadata"].(object)["name"] = binding.Preparation
	supersedes := record.Replaced[0].Lost.PreparationUID
	cm["data"].(object)["record"] = strings.Replace(text(cm, "data", "record"), `"phase"`, `"supersedes":"`+supersedes+`","phase"`, 1)
	j, err := preparedTemporaryBinding(cm, binding)
	if err != nil || j.Supersedes != supersedes || preparationJournalName(j) != binding.Preparation {
		t.Fatal("the replacement receipt was refused:", err)
	}
	p := preparation{target: binding.Name, name: binding.Preparation, temporarySelection: "temporary-v1-1", supersedes: supersedes}
	if err = p.validateRecord(j); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*preparation, *journal){
		"original receipt name":    func(p *preparation, _ *journal) { p.name = "longhorn-v2-prepare-temporary-v1-1" },
		"different lost receipt":   func(p *preparation, _ *journal) { p.supersedes = "12345678-1234-4234-8234-999999999999" },
		"ordinary preparation":     func(p *preparation, _ *journal) { p.supersedes = "" },
		"supersedes a non-receipt": func(p *preparation, j *journal) { p.supersedes, j.Supersedes = "receipt", "receipt" },
		"retained profile": func(_ *preparation, j *journal) {
			j.Schema, j.RetainedRawUUID, j.RetainedExtentDigest = 3, "12345678-1234-4234-8234-000000000089", strings.Repeat("f", 64)
		},
	} {
		next, nextJournal := p, j
		change(&next, &nextJournal)
		if next.validateRecord(nextJournal) == nil {
			t.Fatalf("%s: a mismatched replacement receipt was accepted", name)
		}
	}
	original := binding
	original.Preparation = ""
	if _, err = preparedTemporaryBinding(cm, original); err == nil {
		t.Fatal("a replacement receipt prepared an original member")
	}
	lost := record.Replaced[0].Lost
	lostReceipt := temporaryPreparedFixture(t, lost)
	if _, err = preparedTemporaryBinding(lostReceipt, binding); err == nil {
		t.Fatal("the lost member's receipt prepared its replacement")
	}
}

// After a replacement the recorded assignment, not the sort order, resolves
// each selection, and only onto the verified roster.
func TestAssignedSelectionFollowsTheRecordedReplacement(t *testing.T) {
	pools, err := configuredMigrationPools(poolConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	nodes := temporaryInventoryRoster()
	replacement := migrationNodeFixture("v1", "f00000000000004")
	replacement["metadata"].(object)["uid"] = "node-replacement"
	replacement["spec"].(object)["providerID"] = "hcloud://999"
	replacement["status"].(object)["nodeInfo"].(object)["systemUUID"] = "hardware-replacement"
	replacement["status"].(object)["nodeInfo"].(object)["bootID"] = "12345678-1234-4234-8234-000000000099"
	nodes[0] = replacement
	survivor, retained := text(nodes[1], "metadata", "name"), text(nodes[2], "metadata", "name")
	sorted, _, err := resolveTemporaryInventoryTarget("temporary-v1-1", nodes, pools)
	if err != nil || sorted != survivor {
		t.Fatalf("fixture no longer sorts the survivor first: %s %v", sorted, err)
	}
	assignment := map[string]string{"temporary-v1-1": replacement["metadata"].(object)["name"].(string), "temporary-v1-2": survivor, "temporary-v2-1": retained}
	for selection, expected := range assignment {
		got, digest, err := resolveTemporaryAssignedTarget(selection, nodes, pools, assignment)
		if err != nil || got != expected || len(digest) != 64 {
			t.Fatalf("%s resolved to %s: %v", selection, got, err)
		}
	}
	for name, change := range map[string]func(map[string]string){
		"unknown node":       func(a map[string]string) { a["temporary-v1-1"] = "autoscale-longhorn-v1-abc" },
		"duplicate member":   func(a map[string]string) { a["temporary-v1-1"] = survivor },
		"missing selection":  func(a map[string]string) { delete(a, "temporary-v2-1") },
		"crossed pools":      func(a map[string]string) { a["temporary-v1-1"], a["temporary-v2-1"] = retained, a["temporary-v1-1"] },
		"extra selection":    func(a map[string]string) { a["temporary-v1-3"] = "autoscale-longhorn-v1-abc" },
		"lost member listed": func(a map[string]string) { a["temporary-v1-1"] = replacementLost },
	} {
		changed := maps.Clone(assignment)
		change(changed)
		if _, _, err := resolveTemporaryAssignedTarget("temporary-v1-2", nodes, pools, changed); err == nil {
			t.Fatalf("%s: an assignment outside the verified roster was accepted", name)
		}
	}
}

// A resumed run continues its own recorded replacement without a write, and
// adopts another run's record only after proving that run ended.
func TestReplacementResumeAdoptsOnlyItsOwnOrAnEndedRecord(t *testing.T) {
	record := recordedReplacementFixture()
	r, _ := replacementFixture(t, record, replacementLost, replacementNew)
	r.a.owner, r.a.source = record.OwnerRun, record.Source
	plan, err := r.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	r.rebind = func(context.Context, replacementPlan, temporaryV2Binding) (temporaryV2Binding, error) {
		return temporaryV2Binding{}, errTemporaryReplacement
	}
	if _, _, err = r.claim(t.Context(), plan); err == nil {
		t.Fatal("a recorded replacement whose disk changed was resumed")
	}
	r.rebind = func(_ context.Context, _ replacementPlan, expected temporaryV2Binding) (temporaryV2Binding, error) {
		if expected != record.Targets["temporary-v1-1"] {
			return temporaryV2Binding{}, errTemporaryReplacement
		}
		return expected, nil
	}
	if _, resumed, err := r.claim(t.Context(), plan); err != nil || resumed.Version != 2 || resumed.Targets["temporary-v1-1"].Name != replacementNew {
		t.Fatal("a run did not continue its own recorded replacement:", err)
	}
	r.a.owner = "456"
	if _, _, err = r.claim(t.Context(), plan); err == nil {
		t.Fatal("another run's record was adopted without proof that run ended")
	}
}

// lostNodeKube answers replacementKube's reads, the current-main check and
// JSON patches of the lost member's Longhorn node, which apply changes.
type lostNodeKube struct {
	replacementKube
	source  string
	patches []string
	apply   func(object)
}

func (k *lostNodeKube) run(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if program == "git" {
		return []byte(k.source + "\trefs/heads/main\n"), nil
	}
	if program == "kubectl" && len(args) > 4 && args[2] == "patch" {
		if k.apply == nil || args[3] != "nodes.longhorn.io" || args[4] != replacementLost {
			return nil, fmt.Errorf("unexpected patch %v", args)
		}
		k.patches = append(k.patches, string(input))
		k.apply(k.replacementKube["nodes.longhorn.io/"+replacementLost])
		return nil, nil
	}
	return k.replacementKube.run(ctx, input, program, args...)
}

// Longhorn refuses to delete a node record that still allows scheduling, even
// once its Kubernetes node is gone. Cleanup switches scheduling off first,
// bound to the observed record, and only while it is still on.
func TestLostNodeSchedulingIsSwitchedOffBeforeItsRecordIsRemoved(t *testing.T) {
	recorded := recordedReplacementFixture()
	recorded.OwnerRun = "456"
	plan := replacementPlan{lost: recorded.Replaced[0].Lost}
	switchOff := func(n object) {
		n["spec"].(object)["allowScheduling"] = false
		n["metadata"].(object)["resourceVersion"] = "8"
	}
	for name, tc := range map[string]struct {
		node    func(object)
		apply   func(object)
		patched bool
		refused bool
	}{
		"scheduling on":       {apply: switchOff, patched: true},
		"scheduling off":      {node: func(n object) { n["spec"].(object)["allowScheduling"] = false }},
		"already terminating": {node: func(n object) { n["metadata"].(object)["deletionTimestamp"] = "2026-12-18T13:24:42Z" }},
		"still scheduling":    {apply: func(n object) { n["metadata"].(object)["resourceVersion"] = "8" }, patched: true, refused: true},
		"replaced under its name": {apply: func(n object) {
			switchOff(n)
			n["metadata"].(object)["uid"] = "another-longhorn-uid"
		}, patched: true, refused: true},
		"ready again": {apply: func(n object) {
			switchOff(n)
			n["status"] = object{"conditions": readyConditions()}
		}, patched: true, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			r, kube := replacementFixture(t, recorded, replacementLost, replacementNew)
			node := resource(replacementLost)
			meta := node["metadata"].(object)
			meta["namespace"], meta["uid"], meta["resourceVersion"] = "longhorn-system", plan.lost.LonghornUID, "7"
			node["spec"] = object{"allowScheduling": true}
			node["status"] = object{"conditions": []any{object{"type": "Ready", "status": "False", "reason": "KubernetesNodeGone"}}}
			if tc.node != nil {
				tc.node(node)
			}
			kube["nodes.longhorn.io/"+replacementLost] = node
			k := &lostNodeKube{replacementKube: kube, source: r.a.source, apply: tc.apply}
			r.a.c.run = k.run
			cm, record, err := r.a.read(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			observed, err := json.Marshal(node)
			if err != nil {
				t.Fatal(err)
			}
			var storage object
			if err = json.Unmarshal(observed, &storage); err != nil {
				t.Fatal(err)
			}
			got, err := r.unscheduleLostNode(context.Background(), plan, text(cm, "metadata", "uid"), record, storage)
			if tc.patched != (len(k.patches) == 1) || len(k.patches) > 1 {
				t.Fatalf("patches = %v, want patched %v", k.patches, tc.patched)
			}
			if tc.patched {
				want := `[{"op":"test","path":"/metadata/uid","value":"` + plan.lost.LonghornUID + `"},` +
					`{"op":"test","path":"/metadata/resourceVersion","value":"7"},` +
					`{"op":"replace","path":"/spec/allowScheduling","value":false}]`
				if k.patches[0] != want {
					t.Fatalf("patch = %s, want %s", k.patches[0], want)
				}
			}
			if tc.refused {
				if err == nil {
					t.Fatalf("accepted %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if value(got, "spec", "allowScheduling") == true && value(got, "metadata", "deletionTimestamp") == nil {
				t.Fatalf("still schedulable: %v", got)
			}
			if tc.patched && text(got, "metadata", "resourceVersion") != "8" {
				t.Fatalf("returned the stale record %v", got)
			}
		})
	}
}
