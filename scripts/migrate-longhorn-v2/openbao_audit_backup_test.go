package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestOpenBaoAuditBackupBindsLocationSpecAcrossHealthChecks(t *testing.T) {
	location, _, _ := seedBackupInputFixture()
	metadata, status := valueObject(location, "metadata"), valueObject(location, "status")
	metadata["generation"] = float64(8)
	now := time.Now().UTC()
	status["lastValidationTime"] = now.Add(-time.Minute).Format(time.RFC3339)
	c := client{
		context: "admin@prod",
		run: func(_ context.Context, _ []byte, _ string, _ ...string) ([]byte, error) {
			return json.Marshal(location)
		},
	}
	identity, spec, err := c.readOpenBaoAuditBackupLocation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	metadata["generation"], metadata["resourceVersion"] = float64(9), "18"
	status["lastValidationTime"] = now.Add(-time.Second).Format(time.RFC3339Nano)
	current, digest, err := c.readOpenBaoAuditBackupLocation(t.Context())
	if err != nil || current != identity || digest != spec {
		t.Fatal("a status-only update changed the verified location binding")
	}
	valueObject(location, "spec", "objectStorage")["prefix"] = "replacement"
	current, digest, err = c.readOpenBaoAuditBackupLocation(t.Context())
	if err != nil || current != identity || digest == spec {
		t.Fatal("an in-place change of the storage prefix did not change the binding")
	}
	metadata["uid"] = "recreated-location"
	current, _, err = c.readOpenBaoAuditBackupLocation(t.Context())
	if err != nil || current == identity {
		t.Fatal("a replacement location did not change the binding")
	}
	status["phase"] = "Unavailable"
	if _, _, err := c.readOpenBaoAuditBackupLocation(t.Context()); err == nil {
		t.Fatal("accepted an unavailable location")
	}
}

func TestOpenBaoAuditBackupWorkflowOffersMemberScopedRead(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/prepare-longhorn-v2-node.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			Dispatch struct {
				Inputs map[string]struct{ Options []string }
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	for _, operation := range workflow.On.Dispatch.Inputs["operation"].Options {
		if operation == "observe-openbao-audit-backup" &&
			strings.Contains(string(raw), "observe-openbao-audit-backup:openbao-[012]$") {
			return
		}
	}
	t.Fatal("the guarded workflow must expose the member-specific backup confirmation read")
}

func TestOpenBaoAuditBackupObservationMainEntryPoint(t *testing.T) {
	const helper = "PLATFORM_TEST_OPENBAO_AUDIT_BACKUP_OBSERVATION_MAIN"
	if os.Getenv(helper) == "1" {
		os.Args = os.Args[:1]
		main()
		return
	}
	for _, trial := range []struct {
		name, ref, wantError string
		wantRead             bool
	}{
		{"confirmed main", "refs/heads/main", errOpenBaoAuditArchive.Error(), true},
		{"untrusted branch", "refs/heads/feature", "the confirmed first-attempt main workflow is required", false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "source-read")
			if err := os.WriteFile(filepath.Join(dir, "ksail.prod.yaml"), poolConfigFixture(), 0o600); err != nil {
				t.Fatal(err)
			}
			const gitStub = "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$PLATFORM_TEST_SOURCE_READ\"\nexit 1\n"
			if err := os.WriteFile(filepath.Join(dir, "git"), []byte(gitStub), 0o700); err != nil {
				t.Fatal(err)
			}
			env := dispatchFixture()
			env["LONGHORN_V2_OPERATION"] = observeOpenBaoAuditBackupOperation
			env["LONGHORN_V2_CONFIRM"] = observeOpenBaoAuditBackupOperation + ":openbao-2"
			env["LONGHORN_V2_NODE"], env["LONGHORN_V2_DATABASE"] = "", ""
			env["GITHUB_REF"] = trial.ref
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOpenBaoAuditBackupObservationMainEntryPoint$")
			cmd.Dir = dir
			cmd.Env = []string{helper + "=1", "PATH=" + dir, "PLATFORM_TEST_SOURCE_READ=" + marker}
			if coverDir := os.Getenv("GOCOVERDIR"); coverDir != "" {
				cmd.Env = append(cmd.Env, "GOCOVERDIR="+coverDir)
			}
			for key, val := range env {
				cmd.Env = append(cmd.Env, key+"="+val)
			}
			output, err := cmd.CombinedOutput()
			if err == nil || strings.TrimSpace(string(output)) != trial.wantError {
				t.Fatalf("unexpected protected observer result: %v: %s", err, output)
			}
			read, err := os.ReadFile(marker)
			if !trial.wantRead && !os.IsNotExist(err) {
				t.Fatalf("unauthorized observer reached an external command: %v", err)
			}
			const want = "ls-remote\n--exit-code\nhttps://github.com/devantler-tech/platform.git\nrefs/heads/main\n"
			if trial.wantRead && (err != nil || string(read) != want) {
				t.Fatalf("confirmed observer did not reach the exact read-only source check: %v: %s", err, read)
			}
		})
	}
}

func TestOpenBaoAuditBackupObservationLimitsCommands(t *testing.T) {
	const prefix = "--context=admin@prod --request-timeout=20s "
	for _, trial := range []struct {
		args string
		want bool
	}{
		{"get persistentvolumeclaim audit-openbao-2 --output=json --namespace=openbao", true},
		{"get pod --output=json --namespace=openbao", true},
		{"get statefulset openbao --output=json --namespace=openbao", true},
		{"get persistentvolume pvc-example --output=json", true},
		{"get volumes.longhorn.io pvc-example --output=json --namespace=longhorn-system", true},
		{"get persistentvolumeclaim audit-openbao-3 --output=json --namespace=openbao", false},
		{"get pod --output=json --all-namespaces", false},
		{"get secret archive-read --output=json --namespace=openbao", false},
		{"delete persistentvolumeclaim audit-openbao-2 --output=json --namespace=openbao", false},
	} {
		if got := openBaoAuditBackupReadAllowed("kubectl", strings.Fields(prefix+trial.args)...); got != trial.want {
			t.Errorf("authorization for %q = %t, want %t", trial.args, got, trial.want)
		}
	}
}

func TestOpenBaoAuditBackupRequiresOneConfirmedMemberOnFirstMainAttempt(t *testing.T) {
	const member = "openbao-2"
	confirmation := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, key, value string
	}{
		{name: "exact first protected attempt"},
		{name: "branch", key: "GITHUB_REF", value: "refs/heads/feature"},
		{name: "retry", key: "GITHUB_RUN_ATTEMPT", value: "2"},
		{name: "unexpected worker", key: "LONGHORN_V2_NODE", value: "prod-worker-1"},
		{name: "unexpected database", key: "LONGHORN_V2_DATABASE", value: "kagent-db"},
		{name: "foreign member", key: "LONGHORN_V2_CONFIRM", value: "backup-openbao-audit:openbao-3:" + confirmation},
		{name: "short confirmation", key: "LONGHORN_V2_CONFIRM", value: "backup-openbao-audit:openbao-2:abc"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{
				"LONGHORN_V2_OPERATION": backupOpenBaoAuditOperation, "LONGHORN_V2_CONFIRM": backupOpenBaoAuditOperation + ":" + member + ":" + confirmation,
				"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REPOSITORY": "devantler-tech/platform",
				"GITHUB_REF": "refs/heads/main", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          strings.Repeat("b", 40), "GITHUB_RUN_ID": "12345678901",
			}
			if tt.key != "" {
				env[tt.key] = tt.value
			}
			req, err := authorizeOpenBaoAuditBackup(func(key string) string { return env[key] })
			if (err == nil) != (tt.key == "") || err == nil && (req.Member != member || req.Confirmation != confirmation) {
				t.Fatalf("unexpected workflow authorization: %v", err)
			}
		})
	}
}

func TestOpenBaoAuditBackupTargetsOnePodAndOneCapacity(t *testing.T) {
	backup, policy := openBaoAuditBackupAssets("openbao-2", "12345678901")
	if text(backup, "metadata", "namespace") != "velero" ||
		text(policy, "metadata", "namespace") != "velero" ||
		text(backup, "spec", "resourcePolicy", "name") != text(policy, "metadata", "name") ||
		text(backup, "spec", "labelSelector", "matchLabels", "statefulset.kubernetes.io/pod-name") != "openbao-2" {
		t.Fatal("backup can select a Pod outside the reviewed member")
	}
	assertList(t, backup, []string{"openbao"}, "includedNamespaces")
	assertList(t, backup, []string{"pods"}, "includedResources")
	for _, field := range []string{"includeClusterResources", "snapshotVolumes", "snapshotMoveData", "defaultVolumesToFsBackup"} {
		if value(backup, "spec", field) != false {
			t.Fatalf("backup must explicitly disable %s", field)
		}
	}
	if value(policy, "immutable") != true || text(policy, "data", "policy.yaml") != openBaoAuditVolumePolicy {
		t.Fatal("backup policy must be immutable and match the fixed selector")
	}
}

func assertList(t *testing.T, item object, want []string, field string) {
	t.Helper()
	match, ok := value(item, "spec", field).([]any)
	if !ok || len(match) != len(want) {
		t.Fatalf("unexpected %s", field)
	}
	for i, entry := range match {
		if entry != want[i] {
			t.Fatalf("unexpected %s", field)
		}
	}
}

func TestOpenBaoAuditBackupRejectsOtherTransfersForItsParent(t *testing.T) {
	const uid = "bcfce823-2245-4e27-97fa-22834bd3aa52"
	backup := object{"apiVersion": "velero.io/v1", "kind": "Backup", "metadata": object{
		"name": "audit", "uid": uid,
	}}
	transfer := object{"metadata": object{"labels": object{"velero.io/backup-uid": uid}}}
	foreign := object{"metadata": object{"labels": object{"velero.io/backup-uid": "another-backup"}}}
	if got := openBaoAuditBackupTransfers(backup, []object{foreign, transfer}); len(got) != 1 {
		t.Fatal("expected only the selected parent's transfer")
	}
	for _, second := range []object{
		{"spec": object{"tags": object{"backup-uid": uid}}, "metadata": object{"name": "another-volume"}},
		{"metadata": object{"labels": object{"velero.io/backup-name": "audit"}}},
		{"metadata": object{"ownerReferences": []any{object{"apiVersion": "velero.io/v1", "kind": "Backup", "name": "audit", "uid": uid, "controller": true}}}},
	} {
		if got := openBaoAuditBackupTransfers(backup, []object{transfer, second}); len(got) != 2 {
			t.Fatal("expected both transfers to prevent accepting an audit-only backup")
		}
	}
}

func TestOpenBaoAuditBackupRequiresOneAuditAndOneSmallerRaftVolume(t *testing.T) {
	const member = "openbao-2"
	for _, variant := range []string{"serving pair", "extra PVC", "other audit claim", "missing audit", "inline CSI", "wrong pod label", "unready", "foreign owner"} {
		t.Run(variant, func(t *testing.T) {
			sts := object{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": object{"name": "openbao", "uid": "owning-sts"},
				"status": object{"updateRevision": "current"}}
			podVolumes := []any{
				object{"name": "data", "persistentVolumeClaim": object{"claimName": "data-" + member}},
				object{"name": "audit", "persistentVolumeClaim": object{"claimName": "audit-" + member}},
				object{"name": "home", "emptyDir": object{}},
			}
			// Template adoption leaves the healthy serving Pods on their
			// previous revision. The current native controller still owns them.
			labels := object{"statefulset.kubernetes.io/pod-name": member, "controller-revision-hash": "previous"}
			conditions := []any{object{"type": "Ready", "status": "True"}}
			owner := object{"apiVersion": "apps/v1", "kind": "StatefulSet", "name": "openbao", "uid": "owning-sts", "controller": true}
			switch variant {
			case "extra PVC":
				podVolumes = append(podVolumes, object{"name": "new", "persistentVolumeClaim": object{"claimName": "unknown"}})
			case "other audit claim":
				podVolumes[1] = object{"name": "audit", "persistentVolumeClaim": object{"claimName": "audit-openbao-1"}}
			case "missing audit":
				podVolumes = podVolumes[:1]
			case "inline CSI":
				podVolumes = append(podVolumes, object{"name": "csi", "csi": object{"driver": "driver.longhorn.io"}})
			case "wrong pod label":
				labels["statefulset.kubernetes.io/pod-name"] = "openbao-0"
			case "unready":
				conditions = nil
			case "foreign owner":
				owner["uid"] = "someone-else"
			}
			pod := object{"apiVersion": "v1", "kind": "Pod", "metadata": object{"name": member, "namespace": "openbao",
				"uid": "1139d250-cb27-4fed-9c14-49f52478f88f", "resourceVersion": "3", "labels": labels, "ownerReferences": []any{owner}},
				"spec": object{"volumes": podVolumes, "securityContext": object{"runAsUser": float64(100), "runAsGroup": float64(1000), "fsGroup": float64(1000)},
					"containers": []any{object{"name": "openbao", "volumeMounts": []any{
						object{"name": "audit", "mountPath": "/openbao/audit"}, object{"name": "data", "mountPath": "/openbao/data"},
					}}}},
				"status": object{"phase": "Running", "conditions": conditions}}
			if openBaoAuditBackupPodMatches(pod, sts, member) != (variant == "serving pair") {
				t.Fatal("unexpected serving audit Pod qualification")
			}
		})
	}
}
