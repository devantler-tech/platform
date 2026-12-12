package main

import "testing"

func TestClickHouseCutoverCopiesToTheVerifiedStageClaim(t *testing.T) {
	record := clickHouseCutoverFixture(t)
	assets, err := record.copyAssets()
	if err != nil {
		t.Fatal(err)
	}
	volumes := value(assets.Pod, "spec", "volumes").([]any)
	original, destination := record.Rebind.OriginalClaim.Name, record.Stage.Claim.Name
	if text(volumes[0].(object), "persistentVolumeClaim", "claimName") != destination ||
		text(volumes[1].(object), "persistentVolumeClaim", "claimName") != original ||
		value(volumes[1].(object), "persistentVolumeClaim", "readOnly") != true ||
		text(assets.Pod, "metadata", "annotations", corootClickHouseCopyOwner) != record.Run+":"+record.Source ||
		text(assets.Gate, "data", "state") != "hold" {
		t.Fatal("the cutover must preserve the prepared target and exact read-only original")
	}
	if text(volumes[0].(object), "name") != "destination" ||
		text(assets.Pod, "metadata", "annotations", "backup.velero.io/backup-volumes-excludes") != "destination" {
		t.Fatal("Velero must skip the temporary copy destination in filesystem backups")
	}
}

func TestCorootClickHouseCopyAssetsPreserveSourceMountAndFenceNetwork(t *testing.T) {
	const run = "12345678901"
	const source = "0123456789abcdef0123456789abcdef01234567"
	member := corootClickHouseSource{
		Pod:  benchmarkResource{Name: corootClickHouseController + "-0", Namespace: corootClickHouseNamespace},
		Node: "prod-worker-1",
		Volume: providerVolumeClaim{
			Namespace: corootClickHouseNamespace, Claim: "data-" + corootClickHouseController + "-0",
			RequestedBytes: 35 * recoveryGiB,
		},
	}
	destination := corootClickHouseClaimStem + "12345678902"
	assets, err := corootClickHouseCopyAssets(run, source, member, destination)
	if err != nil {
		t.Fatal(err)
	}
	copySpec := valueObject(assets.Pod, "spec")
	if value(copySpec, "securityContext", "fsGroup") != nil ||
		value(copySpec, "securityContext", "fsGroupChangePolicy") != nil ||
		value(copySpec, "automountServiceAccountToken") != false ||
		text(assets.Pod, "metadata", "labels", corootClickHouseCopyLabel) != run {
		t.Fatal("copy mounts preserve ownership and receive no cluster credential")
	}
	volumes, _ := value(copySpec, "volumes").([]any)
	if len(volumes) != 3 {
		t.Fatal("the copy must mount exactly the destination, original and gate")
	}
	original, _ := volumes[1].(object)
	if text(original, "persistentVolumeClaim", "claimName") != member.Volume.Claim ||
		value(original, "persistentVolumeClaim", "readOnly") != true ||
		text(assets.Gate, "data", "state") != "hold" ||
		value(assets.Isolation, "spec", "ingressDeny") == nil || value(assets.Isolation, "spec", "egressDeny") == nil {
		t.Fatal("the exact original must be read only, fenced in both directions and held at creation")
	}
	member.Volume.Claim = "unrelated"
	if _, err := corootClickHouseCopyAssets(run, source, member, destination); err == nil {
		t.Fatal("an unrelated claim cannot become a copy source")
	}
}
