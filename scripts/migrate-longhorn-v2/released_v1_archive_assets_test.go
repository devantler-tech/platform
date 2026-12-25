package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReleasedV1ArchiveUsesSeparateDestinationInitialization(t *testing.T) {
	run := "123"
	source := strings.Repeat("a", 40)
	assets, err := newReleasedV1ArchiveAssets(run, source, "prod-worker-1", "2Gi")
	if err != nil {
		t.Fatal(err)
	}
	namespace := assets.namespace()
	if text(namespace, "metadata", "name") != archiveFixtureNamespace ||
		text(namespace, "metadata", "labels", "pod-security.kubernetes.io/enforce") != "restricted" ||
		text(namespace, "metadata", "labels", "velero.io/exclude-from-backup") != "true" {
		t.Fatal("the isolated archive namespace is not restricted")
	}
	claim := assets.destination()
	if text(claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(claim, "spec", "resources", "requests", "storage") != "2Gi" ||
		text(claim, "metadata", "namespace") != archiveFixtureNamespace ||
		value(claim, "spec", "dataSource") != nil || value(claim, "spec", "volumeName") != nil {
		t.Fatal("the archive destination does not request independent V2 storage")
	}
	initializer := assets.initializePod()
	if value(initializer, "spec", "securityContext", "fsGroup") != float64(26) {
		t.Fatal("the destination initializer must make its filesystem writable as UID 26")
	}
	if volumes, ok := value(initializer, "spec", "volumes").([]any); !ok || len(volumes) != 1 {
		t.Fatal("initialization must mount only the destination")
	}
	copyPod := assets.copyPod()
	if value(copyPod, "spec", "securityContext", "fsGroup") != nil ||
		value(copyPod, "spec", "automountServiceAccountToken") != false ||
		value(copyPod, "spec", "hostUsers") != false ||
		text(copyPod, "metadata", "labels", releasedV1ArchiveRunLabel) != run {
		t.Fatal("the archive reader can change source ownership, reach credentials or evade isolation")
	}
	volumes := value(copyPod, "spec", "volumes").([]any)
	original, ok := volumes[0].(object)
	if !ok || text(original, "persistentVolumeClaim", "claimName") != releasedV1ArchiveClaim ||
		value(original, "persistentVolumeClaim", "readOnly") != true {
		t.Fatal("the temporary original claim is not read-only")
	}
	container := value(copyPod, "spec", "containers").([]any)[0].(object)
	mounts := value(container, "volumeMounts").([]any)
	if text(mounts[0].(object), "mountPath") != "/source" || value(mounts[0].(object), "readOnly") != true ||
		text(container, "image") != releasedV1ArchiveImage || value(container, "securityContext", "allowPrivilegeEscalation") != false {
		t.Fatal("the fixed copy container can write the original or gain privileges")
	}
	policy := assets.isolation().denyPolicy(run, source, releasedV1ArchiveOwner)
	if text(policy, "spec", "endpointSelector", "matchLabels", releasedV1ArchiveRunLabel) != run ||
		value(policy, "spec", "ingressDeny") == nil || value(policy, "spec", "egressDeny") == nil {
		t.Fatal("the archive copy is outside its complete network deny policy")
	}
}

func TestReleasedV1ArchiveAssetsRejectUnqualifiedScope(t *testing.T) {
	for _, scope := range [][4]string{
		{"0", strings.Repeat("a", 40), "prod-worker-1", "2Gi"},
		{"123", "unsigned", "prod-worker-1", "2Gi"},
		{"123", strings.Repeat("a", 40), "prod-control-plane-1", "2Gi"},
		{"123", strings.Repeat("a", 40), "prod-worker-1", "0"},
	} {
		if _, err := newReleasedV1ArchiveAssets(scope[0], scope[1], scope[2], scope[3]); err == nil {
			t.Fatal("the archive assets accepted an unqualified scope")
		}
	}
}

func TestReleasedV1ArchivePodMatchesKubernetesMountEncoding(t *testing.T) {
	assets, err := newReleasedV1ArchiveAssets("123", strings.Repeat("a", 40), "prod-worker-1", "2Gi")
	if err != nil {
		t.Fatal(err)
	}
	for _, desired := range []object{assets.initializePod(), assets.copyPod()} {
		name := text(desired, "metadata", "name")
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(desired)
			if err != nil {
				t.Fatal(err)
			}
			var seen object
			if err := json.Unmarshal(raw, &seen); err != nil {
				t.Fatal(err)
			}
			// The API omits readOnly when writable for both volumes and mounts.
			for _, rawVolume := range value(seen, "spec", "volumes").([]any) {
				claim := valueObject(rawVolume.(object), "persistentVolumeClaim")
				if claim["readOnly"] == false {
					delete(claim, "readOnly")
				}
			}
			container := value(seen, "spec", "containers").([]any)[0].(object)
			for _, rawMount := range value(container, "volumeMounts").([]any) {
				mount := rawMount.(object)
				if mount["readOnly"] == false {
					delete(mount, "readOnly")
				}
			}
			if !matchStorageCopyVolumePodShape(seen, desired, assets.scope(), releasedV1ArchiveOwner) {
				t.Fatal("the reviewed pod shape rejected the Kubernetes API encoding")
			}
		})
	}
}
