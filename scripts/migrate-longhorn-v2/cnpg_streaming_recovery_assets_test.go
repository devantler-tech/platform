package main

import (
	"reflect"
	"strings"
	"testing"
)

func cnpgStreamingRecoverySourceFixture(t *testing.T) cnpgStreamSource {
	t.Helper()
	observation := cnpgStreamObservationFixture(t, 3)
	observation.readOnlyStreamStage = true
	storage := valueObject(observation.Cluster, "spec", "storage")
	storage["storageClass"], storage["resizeInUseVolumes"] = "longhorn-v2", false
	source, err := bindCNPGStreamingRecoverySource(observation, "substrate-db-3")
	if err != nil {
		t.Fatal(err)
	}
	source.Claim = benchmarkResource{Name: source.Member.Name, Namespace: source.Member.Namespace, UID: "d827f800-8471-40c6-815a-7e59617ee620"}
	source.PV = benchmarkResource{Name: "pvc-" + source.Claim.UID, UID: "a4f66240-e801-4624-a98a-af06d7fbfb2f"}
	source.Volume = benchmarkResource{Name: source.PV.Name, Namespace: "longhorn-system", UID: "7860ea13-bc1d-4e4c-9a12-ed34c67dbbed"}
	return source
}

func TestStreamingRecoverySeparatesCredentialedCopyFromIsolatedReplay(t *testing.T) {
	source := cnpgStreamingRecoverySourceFixture(t)
	run, sha := "78901", strings.Repeat("a", 40)
	assets, err := renderCNPGStreamingRecoveryAssets(source, run, sha, "prod-worker-1")
	if err != nil {
		t.Fatal(err)
	}
	if text(assets.BackupClaim, "spec", "storageClassName") != "longhorn-v2" ||
		text(assets.ReplayClaim, "spec", "storageClassName") != "longhorn-v2" ||
		text(assets.BackupClaim, "metadata", "name") == text(assets.ReplayClaim, "metadata", "name") {
		t.Fatal("backup and replay did not receive independent V2 claims")
	}
	backupMounted := false
	for _, raw := range value(assets.ReplayPod, "spec", "volumes").([]any) {
		volume := raw.(object)
		if value(volume, "secret") != nil {
			t.Fatal("the isolated replay has a credential projection")
		}
		if text(volume, "name") == "backup" {
			backupMounted = text(volume, "persistentVolumeClaim", "claimName") == text(assets.BackupClaim, "metadata", "name") &&
				value(volume, "persistentVolumeClaim", "readOnly") == true
		}
	}
	if !backupMounted || value(assets.ReplayPod, "spec", "automountServiceAccountToken") != false {
		t.Fatal("the replay can write its recovery source or obtain an API token")
	}
	runLabel := text(assets.ReplayPolicy, "spec", "endpointSelector", "matchLabels", cnpgStreamingReplayLabel)
	if runLabel != run || text(assets.ReplayPod, "metadata", "labels", cnpgStreamingReplayLabel) != run ||
		text(assets.CopyPod, "metadata", "labels", cnpgStreamingReplayLabel) != "" {
		t.Fatal("the isolated replay policy selects something other than the replay")
	}
	copyLabels := valueObject(assets.CopyIsolation, "spec", "podSelector", "matchLabels")
	if text(copyLabels, cnpgStreamingRunLabel) != run || text(copyLabels, cnpgStreamingPhaseLabel) != "copy" ||
		text(assets.SourcePolicy, "spec", "endpointSelector", "matchLabels", "cnpg.io/instanceName") != source.Member.Name ||
		text(assets.Gate, "data", "state") != "hold" {
		t.Fatal("the initial network and release assets are not bound to the exact copy and standby")
	}
	if !reflect.DeepEqual(value(assets.CopyPolicy, "spec", "ingressDeny"), []any{object{"fromEntities": []any{"all"}}}) ||
		!reflect.DeepEqual(value(assets.CopyPolicy, "spec", "egressDeny"), []any{object{"toEndpoints": []any{object{"matchLabels": object{
			"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}}}}) ||
		value(assets.CopyPolicy, "spec", "enableDefaultDeny", "ingress") != true ||
		value(assets.CopyPolicy, "spec", "enableDefaultDeny", "egress") != true ||
		value(assets.SourcePolicy, "spec", "ingressDeny") != nil {
		t.Fatal("the credentialed client must deny incoming traffic without restricting the serving standby")
	}
	for _, pod := range []object{assets.CopyPod, assets.ReplayPod} {
		container := value(pod, "spec", "containers").([]any)[0].(object)
		if !reflect.DeepEqual(value(container, "securityContext", "seLinuxOptions"), object{}) {
			t.Fatal("the backup Pod must explicitly keep the platform SELinux default")
		}
		if !matchesCNPGStreamingRecoveryPod(pod, pod, source.Cluster.Namespace) {
			t.Fatal("the exact backup Pod did not match")
		}
		spec := valueObject(pod, "spec")
		variant := object{"apiVersion": pod["apiVersion"], "kind": pod["kind"], "metadata": pod["metadata"], "spec": object{}}
		for key, field := range spec {
			valueObject(variant, "spec")[key] = field
		}
		valueObject(variant, "spec")["dnsConfig"] = object{"nameservers": []any{"192.0.2.1"}}
		if matchesCNPGStreamingRecoveryPod(variant, pod, source.Cluster.Namespace) {
			t.Fatal("the backup Pod accepted unexpected DNS after admission")
		}
	}
	source.ReplicationSecret = "another-database-replication"
	if _, err := renderCNPGStreamingRecoveryAssets(source, run, sha, "prod-worker-1"); err == nil {
		t.Fatal("the copy accepted a different database's replication credential")
	}
}

// Cluster policies fill in these fields on a Pod that lacks them. The admission
// check refuses a filled-in Pod, so both Pods have to declare them.
func TestStreamingRecoveryPodsLeaveNothingForClusterPoliciesToAdd(t *testing.T) {
	assets, err := renderCNPGStreamingRecoveryAssets(cnpgStreamingRecoverySourceFixture(t), "78901", strings.Repeat("a", 40), "prod-worker-1")
	if err != nil {
		t.Fatal(err)
	}
	for name, pod := range map[string]object{"copy": assets.CopyPod, "replay": assets.ReplayPod} {
		// prefer-baseline-nodes
		if !reflect.DeepEqual(value(pod, "spec", "affinity"), storageBaselineNodePreference()) {
			t.Errorf("the %s Pod leaves its node preference to a cluster policy", name)
		}
		// add-user-namespaces
		if value(pod, "spec", "hostUsers") == nil {
			t.Errorf("the %s Pod leaves hostUsers to a cluster policy", name)
		}
		// add-security-context and add-baseline-context
		for _, field := range []string{"seccompProfile", "runAsNonRoot", "runAsUser", "runAsGroup", "fsGroup", "fsGroupChangePolicy"} {
			if value(pod, "spec", "securityContext", field) == nil {
				t.Errorf("the %s Pod leaves securityContext.%s to a cluster policy", name, field)
			}
		}
		container := value(pod, "spec", "containers").([]any)[0].(object)
		for _, field := range []string{"allowPrivilegeEscalation", "readOnlyRootFilesystem", "runAsNonRoot", "capabilities", "seccompProfile", "seLinuxOptions"} {
			if value(container, "securityContext", field) == nil {
				t.Errorf("the %s container leaves securityContext.%s to a cluster policy", name, field)
			}
		}
	}
}
