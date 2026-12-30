package main

import (
	_ "embed"
	"errors"
	"net/netip"
	"strings"
)

//go:embed cnpg_stream_copy_payload.sh
var cnpgStreamCopyPayload string

//go:embed cnpg_stream_restore_payload.sh
var cnpgStreamRestorePayload string

const cnpgStreamingRunLabel = "storage.platform.devantler.tech/stream-recovery-run"
const cnpgStreamingPhaseLabel = "storage.platform.devantler.tech/stream-recovery-phase"
const cnpgStreamingReplayLabel = "storage.platform.devantler.tech/stream-recovery-replay"

var errCNPGStreamingRecoveryAssets = errors.New("streaming recovery needs a bound V2 source, immutable image and exact hosted workflow")

type cnpgStreamingRecoveryAssets struct {
	BackupClaim, ReplayClaim, Gate                   object
	CopyIsolation, CopyPolicy, SourcePolicy, CopyPod object
	ReplayPolicy, ReplayPod                          object
}

func renderCNPGStreamingRecoveryAssets(binding cnpgStreamSource, run, source, node string) (cnpgStreamingRecoveryAssets, error) {
	var assets cnpgStreamingRecoveryAssets
	cluster, member := binding.Cluster, binding.Member
	database := strings.TrimSuffix(cluster.Name, "-db")
	namespace := cluster.Namespace
	endpoint, err := netip.ParseAddr(binding.Endpoint)
	if !benchmarkRunPattern.MatchString(run) || !benchmarkSourcePattern.MatchString(source) || !kubeName.MatchString(node) || len(node) > 63 ||
		!knownCNPGStreamingRecoveryDatabase(cluster.Name) ||
		(namespace != "ate-system" || database != "substrate") && (namespace != "kagent" || database != "kagent") ||
		!isolationUID.MatchString(cluster.UID) || !isolationUID.MatchString(member.UID) || member.Namespace != namespace ||
		!strings.HasPrefix(member.Name, cluster.Name+"-") || !kubeName.MatchString(member.Name) ||
		binding.Capacity != "5Gi" || binding.Claim.Name != member.Name || binding.Claim.Namespace != namespace ||
		!isolationUID.MatchString(binding.Claim.UID) || !isolationUID.MatchString(binding.PV.UID) || !isolationUID.MatchString(binding.Volume.UID) ||
		!recoveryDigest.MatchString(binding.Process.Image) || validPostgresState(binding.State) != nil || !binding.State.InRecovery ||
		err != nil || !endpoint.Is4() || !endpoint.IsPrivate() || binding.CertificateHost != cluster.Name+"-ro."+namespace+".svc" ||
		binding.ServerCA != cluster.Name+"-ca" || binding.ReplicationSecret != cluster.Name+"-replication" {
		return assets, errCNPGStreamingRecoveryAssets
	}
	name := "lh-cnpg-stream-" + run
	metadata := func(suffix, phase string) object {
		return object{"name": name + suffix, "namespace": namespace,
			"labels":      object{cnpgStreamingRunLabel: run, cnpgStreamingPhaseLabel: phase, "velero.io/exclude-from-backup": "true"},
			"annotations": object{cnpgStreamingRecoveryOwner: run + ":" + source, "kustomize.toolkit.fluxcd.io/prune": "disabled"}}
	}
	claim := func(suffix, phase string) object {
		return object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": metadata(suffix, phase),
			"spec": object{"storageClassName": "longhorn-v2", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
				"resources": object{"requests": object{"storage": binding.Capacity}}}}
	}
	assets.BackupClaim, assets.ReplayClaim = claim("-backup", "copy"), claim("-replay", "replay")
	assets.Gate = object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata("-gate", "copy"), "data": object{"state": "hold"}}

	const nsLabel = "k8s:io.kubernetes.pod.namespace"
	copySelector := object{"matchLabels": object{cnpgStreamingRunLabel: run, cnpgStreamingPhaseLabel: "copy"}}
	sourceSelector := object{"matchLabels": object{"cnpg.io/cluster": cluster.Name, "cnpg.io/instanceName": member.Name}}
	postgresPort := []any{object{"ports": []any{object{"port": "5432", "protocol": "TCP"}}}}
	policy := func(suffix, phase string, spec object) object {
		return object{"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy", "metadata": metadata(suffix, phase), "spec": spec}
	}
	isolation := func(suffix, phase string, selector object) object {
		return object{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": metadata(suffix, phase),
			"spec": object{"podSelector": selector, "policyTypes": []any{"Ingress", "Egress"}}}
	}
	assets.CopyIsolation = isolation("-copy-isolation", "copy", copySelector)
	assets.CopyPolicy = policy("-copy", "copy", object{
		"endpointSelector": copySelector, "enableDefaultDeny": object{"ingress": true, "egress": true},
		// Cilium can add an implicit host ingress allow to default-deny Pods.
		// Deny ingress explicitly on this client while it holds replication credentials.
		"ingressDeny": []any{object{"fromEntities": []any{"all"}}},
		// Every namespace gets an allow-dns policy for all of its Pods. This client
		// connects by address, so names stay closed to it.
		"egressDeny": []any{object{"toEndpoints": []any{object{"matchLabels": object{
			nsLabel: "kube-system", "k8s-app": "kube-dns",
		}}}}},
		"egress": []any{object{"toEndpoints": []any{object{"matchLabels": object{
			nsLabel: namespace, "cnpg.io/cluster": cluster.Name, "cnpg.io/instanceName": member.Name,
		}}}, "toPorts": postgresPort}},
	})
	// This additive rule grants the temporary client access to the selected
	// replication endpoint without changing the existing default-deny mode.
	assets.SourcePolicy = policy("-stream-source", "copy", object{
		"endpointSelector": sourceSelector, "enableDefaultDeny": object{"ingress": false, "egress": false},
		"ingress": []any{object{"fromEndpoints": []any{object{"matchLabels": object{
			nsLabel: namespace, cnpgStreamingRunLabel: run, cnpgStreamingPhaseLabel: "copy",
		}}}, "toPorts": postgresPort}},
	})
	assets.ReplayPolicy = cnpgStreamingReplayIsolation(namespace).denyPolicy(run, source, cnpgStreamingRecoveryOwner)

	volume := func(name, claim string, readOnly bool) object {
		source := object{"claimName": claim}
		if readOnly {
			source["readOnly"] = true
		}
		return object{"name": name, "persistentVolumeClaim": source}
	}
	memory := func(size string) object {
		return object{"name": "run", "emptyDir": object{"medium": "Memory", "sizeLimit": size}}
	}
	mount := func(name, path string, readOnly bool) object {
		result := object{"name": name, "mountPath": path}
		if readOnly {
			result["readOnly"] = true
		}
		return result
	}
	secret := func(name, secretName string, keys ...string) object {
		items := make([]any, 0, len(keys))
		for _, key := range keys {
			items = append(items, object{"key": key, "path": key})
		}
		return object{"name": name, "secret": object{"secretName": secretName, "items": items, "defaultMode": float64(0440)}}
	}
	assets.CopyPod = cnpgStreamingRecoveryPod(metadata("-copy", "copy"), binding.Process.Image, node,
		[]any{"/bin/bash", "-ec", cnpgStreamCopyPayload, "cnpg-stream-copy", binding.CertificateHost, binding.Endpoint, binding.State.SystemID, run + ":" + source},
		[]any{volume("backup", name+"-backup", false), memory("8Mi"), secret("tls", binding.ReplicationSecret, "tls.crt", "tls.key"),
			secret("ca", binding.ServerCA, "ca.crt"), object{"name": "gate", "configMap": object{"name": name + "-gate", "defaultMode": float64(0444)}}},
		[]any{mount("backup", "/recovery", false), mount("run", "/run/stream-client", false), mount("tls", "/stream-tls", true),
			mount("ca", "/stream-ca", true), mount("gate", "/gate", true)})
	replayMetadata := metadata("-replay", "replay")
	valueObject(replayMetadata, "labels")[cnpgStreamingReplayLabel] = run
	assets.ReplayPod = cnpgStreamingRecoveryPod(replayMetadata, binding.Process.Image, node,
		[]any{"/bin/bash", "-ec", cnpgStreamRestorePayload, "cnpg-stream-replay", database, binding.State.SystemID,
			binding.State.ReplayLSN, run + ":" + source + ":replay"},
		[]any{volume("backup", name+"-backup", true), volume("replay", name+"-replay", false), memory("16Mi"),
			object{"name": "gate", "configMap": object{"name": name + "-gate", "defaultMode": float64(0444)}}},
		[]any{mount("backup", "/backup", true), mount("replay", "/restore", false), mount("run", "/run/stream-restore", false),
			mount("gate", "/gate", true)})
	return assets, nil
}

func cnpgStreamingReplayIsolation(namespace string) storageCopyIsolationScope {
	return storageCopyIsolationScope{Namespace: namespace, Label: cnpgStreamingReplayLabel, Prefix: "lh-cnpg-stream-isolation-"}
}

func cnpgStreamingRecoveryPod(metadata object, image, node string, command, volumes, mounts []any) object {
	return object{"apiVersion": "v1", "kind": "Pod", "metadata": metadata,
		"spec": object{
			"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
			"hostUsers": true, "dnsPolicy": "None", "dnsConfig": object{"nameservers": []any{"127.0.0.1"}},
			"activeDeadlineSeconds": float64(1100), "nodeSelector": object{"kubernetes.io/hostname": node},
			// Cluster policies add this preference and the container's security
			// defaults to a Pod that lacks them. The admission check refuses a
			// changed Pod, so this one declares them itself.
			"affinity": storageBaselineNodePreference(),
			"securityContext": object{"runAsNonRoot": true, "runAsUser": float64(26), "runAsGroup": float64(26), "fsGroup": float64(26),
				"fsGroupChangePolicy": "OnRootMismatch", "seccompProfile": object{"type": "RuntimeDefault"}},
			"volumes": volumes, "containers": []any{object{
				"name": "postgres", "image": image, "imagePullPolicy": "IfNotPresent", "command": command, "volumeMounts": mounts,
				"securityContext": object{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
					"runAsNonRoot": true, "seccompProfile": object{"type": "RuntimeDefault"},
					"capabilities": object{"drop": []any{"ALL"}}, "seLinuxOptions": object{}},
				"resources": object{"requests": object{"cpu": "50m", "memory": "128Mi"}, "limits": object{"cpu": "1", "memory": "512Mi"}},
			}},
		},
	}
}
