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

func TestFleetDMCopyResourcesFreezeBothClaimsAndTheSourceMount(t *testing.T) {
	stage, original := fleetDMStageCutoverFixture()
	original.StartedAt = "2026-12-03T20:00:00Z"
	record := fleetDMCutoverRecord{Run: "7100002", Source: strings.Repeat("a", 40), AttemptRun: "7100002",
		AttemptSource: strings.Repeat("a", 40), Phase: "stop-verified",
		Witness: fleetDMMySQLCutoverSource{Original: original, Stage: stage, MySQLIdentity: strings.Repeat("c", 64), Journal: benchmarkResource{
			Name: fleetDMStageRecordName, Namespace: fleetDMCutoverJournalNamespace, UID: "10000000-0000-0000-0000-000000000010",
		}}, ShutdownRequested: "2026-12-03T21:00:00Z", ShutdownVerified: "2026-12-03T21:00:02Z",
	}
	gate := fleetDMMySQLCopyGate(record.Run, record.Source)
	pod := fleetDMMySQLCopyPod(record.Run, record.Source, stage.Node, stage.Claim.Name)
	if text(gate, "data", "state") != "hold" || value(pod, "spec", "automountServiceAccountToken") != false {
		t.Fatal("the offline copy could begin without a separate gate or could access Kubernetes")
	}
	if !matchStorageCopyVolumePodShape(pod, pod, fleetDMNamespace, fleetDMCopyOwner) {
		t.Fatal("the planned copy Pod does not match the reviewed storage Pod boundary")
	}
	required := object{"nodeSelectorTerms": []any{object{
		"matchExpressions": []any{object{"key": "kubernetes.io/hostname", "operator": "In", "values": []any{stage.Node}}},
	}}}
	if !reflect.DeepEqual(value(pod, "spec", "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution"), required) {
		t.Fatal("the hcloud source mount must use the exact required baseline hostname at admission")
	}
	volumes := value(pod, "spec", "volumes").([]any)
	originalVolume, destination, gateVolume := volumes[0].(object), volumes[1].(object), volumes[2].(object)
	if text(originalVolume, "persistentVolumeClaim", "claimName") != fleetDMMySQLClaim ||
		value(originalVolume, "persistentVolumeClaim", "readOnly") != true ||
		text(destination, "persistentVolumeClaim", "claimName") != stage.Claim.Name ||
		text(gateVolume, "configMap", "name") != text(gate, "metadata", "name") {
		t.Fatal("the copy Pod could mount an unintended claim or write to the original")
	}
	policy, err := fleetDMMySQLCopyFence(record, "verified-executor")
	if err != nil || len(valueObject(policy, "spec")) != 4 ||
		text(policy, "metadata", "annotations", fleetDMCopyOwner) != record.Run+":"+record.Source {
		t.Fatalf("the admission fence did not bind the exact copy operation: %v", err)
	}
	early := record
	early.Phase, early.ShutdownVerified = "stop-requested", ""
	if _, err := fleetDMMySQLCopyFence(early, "verified-executor"); err == nil {
		t.Fatal("the copy fence opened before original shutdown was verified")
	}
}

func TestFleetDMCopyAdmissionHoldsBeforePausingMySQL(t *testing.T) {
	stage, _ := fleetDMStageCutoverFixture()
	record := fleetDMCutoverRecord{Run: "7100002", Source: strings.Repeat("a", 40), Phase: "pause-requested",
		Witness: fleetDMMySQLCutoverSource{Stage: stage}}
	for _, mode := range []string{"admitted", "denied", "changed placement"} {
		t.Run(mode, func(t *testing.T) {
			requests := 0
			c := client{context: "admin@prod", run: func(_ context.Context, body []byte, program string, args ...string) ([]byte, error) {
				requests++
				if program != "kubectl" || !slices.Equal(args, []string{
					"--context=admin@prod", "--request-timeout=20s", "create", "--filename=/dev/stdin", "--dry-run=server", "--output=json",
				}) {
					t.Fatal("the admission check made a request other than the exact server dry-run")
				}
				if mode == "denied" {
					return nil, errors.New("test admission denial")
				}
				var pod object
				if json.Unmarshal(body, &pod) != nil || text(pod, "metadata", "name") != fleetDMCopyPodStem+record.Run {
					t.Fatal("the admission check did not use the exact future copy pod")
				}
				if mode == "changed placement" {
					valueObject(pod, "spec")["nodeName"] = "different-worker"
				}
				return json.Marshal(pod)
			}}
			if mode == "admitted" {
				if err := c.verifyFleetDMCopyAdmission(t.Context(), record); err != nil {
					t.Fatal(err)
				}
			} else if err := c.continueFleetDMCutover(t.Context(), nil, record); err == nil {
				t.Fatal("an unverified copy pod did not hold the cutover")
			}
			if requests != 1 {
				t.Fatal("admission refusal reached a later request")
			}
		})
	}
}

func TestFleetDMCopyResultRequiresTheExactCompletedInitContainer(t *testing.T) {
	for _, drift := range []string{"", "incomplete status", "different image", "checksum marker absent", "foreign output"} {
		t.Run(drift, func(t *testing.T) {
			terminated := object{"reason": "Completed", "exitCode": float64(0)}
			init := object{"name": "copy", "imageID": fleetDMMySQLImage, "state": object{"terminated": terminated}}
			pod := object{"status": object{"initContainerStatuses": []any{init}}}
			log := fleetDMCopyWaiting + "\n" + fleetDMCopyVerified + "\n"
			switch drift {
			case "incomplete status":
				terminated["exitCode"] = float64(1)
			case "different image":
				init["imageID"] = "mysql:latest"
			case "checksum marker absent":
				log = fleetDMCopyWaiting
			case "foreign output":
				log += fleetDMCopyVerified
			}
			if fleetDMVerifiedCopyResult(pod, []byte(log)) != (drift == "") {
				t.Fatal("unexpected proof of the completed offline copy")
			}
		})
	}
}

func TestFleetDMCopyStopsWaitingForItsFailedPod(t *testing.T) {
	for _, trial := range []struct {
		name, phase, log string
		foreign, readLog bool
		want             string
	}{
		{name: "running", phase: "Pending"},
		{name: "foreign failure", phase: "Failed", foreign: true},
		{name: "recognized phase", phase: "Failed", readLog: true,
			log: "FLEETDM_MYSQL_OFFLINE_COPY=FAILED phase=source-ownership\n", want: "source-ownership"},
		{name: "unreported phase", phase: "Failed", readLog: true, log: fleetDMCopyWaiting, want: "unreported phase"},
		{name: "unrecognized output", phase: "Failed", readLog: true,
			log: "FLEETDM_MYSQL_OFFLINE_COPY=FAILED phase=private-data\n", want: "unreported phase"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			run, source := "7100002", strings.Repeat("a", 40)
			pod := fleetDMMySQLCopyPod(run, source, "copy-worker", "v2-stage")
			valueObject(pod, "metadata")["uid"] = "10000000-0000-0000-0000-000000000010"
			pod["status"] = object{"phase": trial.phase}
			record := fleetDMCutoverRecord{Run: run, Source: source, Copy: fleetDMCopyCheckpoint{Pod: benchmarkIdentity(pod)}}
			if trial.foreign {
				valueObject(pod, "metadata")["uid"] = "10000000-0000-0000-0000-000000000011"
			}
			logs := 0
			c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
				logs++
				if program != "kubectl" || !slices.Equal(args, []string{
					"--context=admin@prod", "--request-timeout=20s", "logs", record.Copy.Pod.Name,
					"--namespace=" + fleetDMNamespace, "--container=copy", "--tail=1",
				}) {
					t.Fatal("terminal failure must read only the recorded copy worker's last log line")
				}
				return []byte(trial.log), nil
			}}
			err := c.checkFleetDMCopyTerminal(t.Context(), record, pod)
			if (logs == 1) != trial.readLog || (logs > 1) {
				t.Fatalf("unexpected copy log reads: %d", logs)
			}
			switch {
			case trial.foreign:
				if !errors.Is(err, errFleetDMCopyQuiescence) || errors.Is(err, errReadinessTerminal) {
					t.Fatalf("unexpected foreign pod failure: %v", err)
				}
			case trial.want == "":
				if err != nil {
					t.Fatal(err)
				}
			default:
				if !errors.Is(err, errReadinessTerminal) || !strings.Contains(err.Error(), trial.want) || strings.Contains(err.Error(), "private-data") {
					t.Fatalf("unexpected terminal failure: %v", err)
				}
			}
		})
	}
}
