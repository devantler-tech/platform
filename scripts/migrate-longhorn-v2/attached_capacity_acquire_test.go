package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestAttachedCapacityIntentBindsOneNamedWorkerAndTerminalOwner(t *testing.T) {
	const uid = "8f83a4ea-349f-4968-8da8-ff1a333d4267"
	const selection = "temporary-v1-1"
	source, name := strings.Repeat("a", 40), attachedCapacityIntentName(selection)
	data := object{"run": "123", "source": source, "artifact": "sha256:" + strings.Repeat("a", 64),
		"activation": uid, "selection": selection, "nodeUID": uid, "providerID": "hcloud://32", "bootID": uid, "providerGB": "56"}
	intent := object{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
		"metadata": object{"name": name, "namespace": "longhorn-system"}, "data": data}
	raw, err := json.Marshal(intent)
	if err != nil || !attachedCapacityIntentAllowed(raw) {
		t.Fatal("the scoped provider intent did not qualify")
	}
	data["providerGB"] = "60"
	raw, err = json.Marshal(intent)
	if err != nil || attachedCapacityIntentAllowed(raw) {
		t.Fatal("the changed spend scope was accepted")
	}
	data["providerGB"] = "56"
	valueObject(intent, "metadata")["uid"] = uid
	valueObject(intent, "metadata")["resourceVersion"] = "4"
	c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
		if input != nil || program != "kubectl" ||
			!slices.Equal(args, []string{"--context=admin@prod", "--request-timeout=20s", "get", "configmap", name, "--output=json", "--namespace=longhorn-system"}) {
			t.Fatal("interrupted owner check escaped the read scope")
		}
		return json.Marshal(intent)
	}}
	run := finishedMigrationRun{Conclusion: "cancelled", Path: ".github/workflows/prepare-longhorn-v2-node.yaml"}
	plan := attachedRawDiskPlan{Run: "123", Source: source, SizeGB: 56, Temporary: &temporaryV2Binding{
		Selection: selection, NodeUID: uid, ProviderID: "hcloud://32", BootID: uid,
	}}
	if !c.attachedCapacityInterruptedOwner(t.Context(), run, plan) {
		t.Fatal("the interrupted writer's exact intent did not qualify for observation")
	}
	data["bootID"] = "cb077216-6a43-4af6-b9cd-909bce2446d9"
	if c.attachedCapacityInterruptedOwner(t.Context(), run, plan) {
		t.Fatal("the intent from different native hardware evidence was accepted")
	}
}

func TestAttachedCapacityAcquisitionRequiresTheExactFirstAttempt(t *testing.T) {
	base := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"GITHUB_SHA":          strings.Repeat("a", 40), "GITHUB_RUN_ID": "500", "GITHUB_ACTOR": "devantler",
		"LONGHORN_V2_OPERATION": acquireAttachedV2Capacity, "LONGHORN_V2_NODE": "temporary-v1-1",
		"LONGHORN_V2_CONFIRM": "attach-v2-capacity:temporary-v1-1:56",
	}
	if err := authorizeAttachedCapacityAcquisition(func(k string) string { return base[k] }); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"GITHUB_RUN_ATTEMPT": "2", "GITHUB_ACTOR": "someone-else", "GITHUB_REF": "refs/heads/another",
		"LONGHORN_V2_NODE": "temporary-v1-2", "LONGHORN_V2_CONFIRM": "attach-v2-capacity:temporary-v1-1:60",
		"LONGHORN_V2_DATABASE": "unexpected",
	} {
		t.Run(k, func(t *testing.T) {
			env := maps.Clone(base)
			env[k] = v
			if err := authorizeAttachedCapacityAcquisition(func(k string) string { return env[k] }); err == nil {
				t.Fatal("an altered acquisition scope was accepted")
			}
		})
	}
}

func TestAttachedCapacityOfferRequiresAnEmptyTargetWithinQuotedRate(t *testing.T) {
	const name = "platform-longhorn-v2-capacity-temporary-v1-1"
	const worker = "autoscale-longhorn-v1-048dc1527c4fba90"
	const volumes = `{"volumes":[{"id":11,"name":"other","assignee":{"type":"server","id":31}}],"meta":{"pagination":{"page":1,"per_page":50,"previous_page":null,"next_page":null,"last_page":1,"total_entries":1}}}`
	for _, trial := range []struct {
		scenario, rate, volumePage string
		accept                     bool
	}{
		{scenario: "verified quote and complete offer", rate: "0.0572", volumePage: volumes, accept: true},
		{scenario: "price changed", rate: "0.0573", volumePage: volumes},
		{scenario: "price malformed", rate: "NaN", volumePage: volumes},
		{scenario: "target already has a disk", rate: "0.0572", volumePage: strings.Replace(volumes, `"id":31`, `"id":32`, 1)},
		{scenario: "prior named disk", rate: "0.0572", volumePage: strings.Replace(volumes, `"other"`, `"`+name+`"`, 1)},
		{scenario: "incomplete page", rate: "0.0572", volumePage: strings.Replace(volumes, `"next_page":null`, `"next_page":2`, 1)},
		{scenario: "legacy server only", rate: "0.0572", volumePage: strings.Replace(volumes, `"assignee":{"type":"server","id":31}`, `"server":32`, 1)},
		{scenario: "different live worker", rate: "0.0572", volumePage: volumes},
	} {
		t.Run(trial.scenario, func(t *testing.T) {
			transport := openBaoProviderTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Host != "api.hetzner.cloud" || req.Header.Get("Authorization") != "Bearer synthetic" {
					t.Fatal("provider offer escaped the read scope")
				}
				var raw string
				switch req.URL.Path {
				case "/v1/servers/32":
					serverName := worker
					if trial.scenario == "different live worker" {
						serverName = "another-worker"
					}
					raw = `{"server":{"id":32,"name":"` + serverName + `","status":"running"}}`
				case "/v1/pricing":
					raw = `{"pricing":{"currency":"EUR","volume":{"price_per_gb_month":{"net":"` + trial.rate + `"}}}}`
				case "/v1/volumes":
					if req.URL.RawQuery != "page=1&per_page=50" {
						t.Fatal("provider inventory was filtered")
					}
					raw = trial.volumePage
				default:
					t.Fatal("unexpected provider path")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(raw))}, nil
			})
			if err := verifyAttachedCapacityOffer(t.Context(), transport, "synthetic", name, worker, 32); trial.accept != (err == nil) {
				t.Fatalf("unexpected offer result: %v", err)
			}
		})
	}
}

func TestCreateAttachedProviderVolumeMakesOneUnformattedRequest(t *testing.T) {
	const name = "platform-longhorn-v2-capacity-temporary-v1-1"
	source := strings.Repeat("a", 40)
	plan := attachedRawDiskPlan{Run: "123", Source: source, SizeGB: 56, ServerID: 32, Temporary: &temporaryV2Binding{Selection: "temporary-v1-1"}}
	for _, outcome := range []string{"known", "ambiguous", "wrong owner"} {
		t.Run(outcome, func(t *testing.T) {
			requests := 0
			transport := openBaoProviderTransport(func(req *http.Request) (*http.Response, error) {
				requests++
				var sent object
				want := object{"name": name, "size": float64(56), "server": float64(32), "automount": false,
					"labels": object{attachedStorageOwnerLabel: "123", attachedStorageSourceLabel: source}}
				if req.Method != http.MethodPost || req.URL.Host != "api.hetzner.cloud" || req.URL.Path != "/v1/volumes" ||
					req.URL.RawQuery != "" || req.Header.Get("Authorization") != "Bearer synthetic" ||
					json.NewDecoder(req.Body).Decode(&sent) != nil || !recoveryJSONEqual(want, sent) {
					t.Fatalf("request changed the selected provider target or device format: %v", sent)
				}
				if outcome == "ambiguous" {
					return nil, errors.New("simulated lost response")
				}
				run := "123"
				if outcome == "wrong owner" {
					run = "124"
				}
				raw := `{"volume":{"id":21,"name":"` + name + `","size":56,"labels":{"longhorn-v2-attachment-run":"` + run + `","longhorn-v2-attachment-source":"` + source + `"}}}`
				return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(raw))}, nil
			})
			id, err := createAttachedProviderVolume(t.Context(), transport, "synthetic", name, plan)
			if requests != 1 || (outcome == "known" && (err != nil || id != 21)) ||
				(outcome != "known" && (err == nil || id != 0)) {
				t.Fatalf("unexpected write timing or result: requests=%d id=%d error=%v", requests, id, err)
			}
		})
	}
}
func TestAttachedCapacitySlotRemainsAvailableAfterOtherWorkerEnrolls(t *testing.T) {
	first := cnpgRecoveryDiskBinding{Selection: "temporary-v1-1", DiskName: temporaryAttachedDiskName}
	reserve := cnpgRecoveryDiskBinding{Selection: temporaryReserveSelection, DiskName: temporaryReserveDiskName}
	for _, trial := range []struct {
		name, selection string
		disks           []cnpgRecoveryDiskBinding
		want            bool
	}{
		{"reserve missing", "temporary-v1-2", []cnpgRecoveryDiskBinding{first}, false},
		{"other slot enrolled", "temporary-v1-2", []cnpgRecoveryDiskBinding{first, reserve}, true},
		{"same slot enrolled", "temporary-v1-1", []cnpgRecoveryDiskBinding{first, reserve}, false},
		{"third worker", temporaryReserveSelection, []cnpgRecoveryDiskBinding{reserve}, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			if got := attachedCapacitySlotAvailable(trial.disks, trial.selection); got != trial.want {
				t.Fatalf("slot availability = %t, want %t", got, trial.want)
			}
		})
	}
}

func TestAttachedAcquisitionRequiresTheSelectedWorkerToLackCapacity(t *testing.T) {
	const uid, name = "8f83a4ea-349f-4968-8da8-ff1a333d4267", "autoscale-longhorn-v1-0000000000000000"
	b := cnpgRecoveryDiskBinding{Selection: "temporary-v1-1", Node: name, NodeUID: uid, DiskUUID: "owned-primary", InstanceManager: "pinned-manager"}
	disks := blockDisksFor(temporaryRawID(b.Selection))
	status := object{"diskUUID": b.DiskUUID, "instanceManagerName": b.InstanceManager,
		"diskPath": text(disks, "longhorn-v2", "path"), "diskType": "block", "diskDriver": "aio",
		"conditions": readyConditions(), "storageMaximum": float64(143 * recoveryGiB),
		"storageAvailable": float64(90 * recoveryGiB), "storageScheduled": float64(400 * recoveryGiB)}
	node := object{"apiVersion": "longhorn.io/v1beta2", "kind": "Node",
		"metadata": object{"name": name, "namespace": "longhorn-system", "uid": uid, "resourceVersion": "4"},
		"spec":     object{"disks": disks}, "status": object{"diskStatus": object{"longhorn-v2": status}}}
	if !attachedCapacityShortfall(node, b) {
		t.Fatal("the measured logical shortfall was not detected")
	}
	status["storageScheduled"] = float64(300 * recoveryGiB)
	if attachedCapacityShortfall(node, b) {
		t.Fatal("the existing worker has room for the planned recovery")
	}
	status["storageAvailable"] = float64(50 * recoveryGiB)
	if !attachedCapacityShortfall(node, b) {
		t.Fatal("the measured physical shortfall was not detected")
	}
	status["diskUUID"] = "replacement-primary"
	if attachedCapacityShortfall(node, b) {
		t.Fatal("an unqualified disk could justify a purchase")
	}
}
