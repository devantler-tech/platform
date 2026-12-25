package main

import (
	"encoding/json"
	"errors"
)

const (
	rustFSStageRecordName = "longhorn-v2-rustfs-stage"
	rustFSStageOwner      = "storage.platform.devantler.tech/rustfs-stage-owner"
	rustFSStageLabel      = "storage.platform.devantler.tech/rustfs-stage-run"
)

var errRustFSStage = errors.New("the isolated RustFS V2 staging reservation is unverified")

type rustFSStageRecord struct {
	Run, Source, AttemptRun, AttemptSource string
	AttemptDispatchSource                  string `json:",omitempty"`
	Confirmation, Node, ProbeRun           string
	Original, OriginalPV, OriginalVolume   benchmarkResource
	Claim, Probe, PV, Volume               benchmarkResource
	Detached                               bool
}

func (r rustFSStageRecord) probeName() string {
	return "rustfs-v2-stage-" + r.Run
}

func (r rustFSStageRecord) valid() bool {
	var zero benchmarkResource
	if !validBenchmarkOwner(r.Run, r.Source) || !validBenchmarkOwner(r.AttemptRun, r.AttemptSource) ||
		r.Run == r.AttemptRun && r.Source != r.AttemptSource ||
		r.AttemptDispatchSource != "" && (r.AttemptDispatchSource == r.AttemptSource || !validBenchmarkOwner(r.AttemptRun, r.AttemptDispatchSource)) ||
		!retentionDigest.MatchString(r.Confirmation) ||
		(!inventoryTarget.MatchString(r.Node) && !inventoryTemporaryNode.MatchString(r.Node)) {
		return false
	}
	originalPV := "pvc-" + r.Original.UID
	if !stageResourceMatches(r.Original, rustFSClaim, rustFSNamespace) ||
		!stageResourceMatches(r.OriginalPV, originalPV, "") ||
		!stageResourceMatches(r.OriginalVolume, originalPV, "longhorn-system") ||
		r.OriginalPV.UID == r.OriginalVolume.UID || r.Claim.UID == r.Original.UID {
		return false
	}
	if r.Claim == zero {
		return r.Probe == zero && r.ProbeRun == "" && r.PV == zero && r.Volume == zero && !r.Detached
	}
	if !stageResourceMatches(r.Claim, rustFSTarget, rustFSNamespace) {
		return false
	}
	if r.Probe == zero {
		return r.ProbeRun == "" && r.PV == zero && r.Volume == zero && !r.Detached
	}
	if !stageResourceMatches(r.Probe, r.probeName(), rustFSNamespace) ||
		!validBenchmarkOwner(r.ProbeRun, r.Source) || r.Probe.UID == r.Claim.UID {
		return false
	}
	if r.PV == zero || r.Volume == zero {
		return r.PV == zero && r.Volume == zero && !r.Detached
	}
	pv := "pvc-" + r.Claim.UID
	return stageResourceMatches(r.PV, pv, "") && stageResourceMatches(r.Volume, pv, "longhorn-system") &&
		r.PV.UID != r.Volume.UID
}

func (r rustFSStageRecord) workflowSource() string {
	if r.AttemptDispatchSource != "" {
		return r.AttemptDispatchSource
	}
	return r.AttemptSource
}

func (r rustFSStageRecord) accepts(next rustFSStageRecord) bool {
	if !r.valid() || !next.valid() || next == r {
		return false
	}
	var zero benchmarkResource
	expected := r
	switch {
	case next.AttemptRun != r.AttemptRun:
		expected.AttemptRun, expected.AttemptSource = next.AttemptRun, next.AttemptSource
		expected.AttemptDispatchSource = next.AttemptDispatchSource
		expected.Confirmation = next.Confirmation
		if r.Claim != zero && r.Probe == zero && next.Probe != zero {
			expected.Probe, expected.ProbeRun = next.Probe, r.AttemptRun
		}
	case r.Claim == zero:
		expected.Claim = next.Claim
	case r.Probe == zero:
		expected.Probe, expected.ProbeRun = next.Probe, r.AttemptRun
	case r.PV == zero && next.Probe == zero && r.ProbeRun != r.AttemptRun:
		expected.Probe, expected.ProbeRun = zero, ""
	case r.PV == zero:
		expected.PV, expected.Volume = next.PV, next.Volume
	case !r.Detached:
		expected.Detached = true
	}
	return expected == next
}

func readRustFSStageRecord(cm object) (rustFSStageRecord, error) {
	var r rustFSStageRecord
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") ||
		text(cm, "metadata", "name") != rustFSStageRecordName || len(valueObject(cm, "data")) != 1 ||
		len(raw) > 8<<10 || json.Unmarshal([]byte(raw), &r) != nil || !r.valid() ||
		text(cm, "metadata", "annotations", rustFSStageOwner) != r.Run+":"+r.Source {
		return rustFSStageRecord{}, errRustFSStage
	}
	canonical, err := json.Marshal(r)
	if err != nil || string(canonical) != raw {
		return rustFSStageRecord{}, errRustFSStage
	}
	return r, nil
}

func (r rustFSStageRecord) object() (object, error) {
	if !r.valid() {
		return nil, errRustFSStage
	}
	body, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"namespace": "longhorn-system", "name": rustFSStageRecordName,
			"annotations": object{rustFSStageOwner: r.Run + ":" + r.Source},
		},
		"data": object{"record": string(body)},
	}, nil
}

func rustFSStageMetadata(r rustFSStageRecord, name string) object {
	return object{
		"name": name, "namespace": rustFSNamespace,
		"annotations": object{rustFSStageOwner: r.Run + ":" + r.Source},
		"labels":      object{rustFSStageLabel: r.Run},
	}
}

func rustFSStageClaim(r rustFSStageRecord) object {
	metadata := rustFSStageMetadata(r, rustFSTarget)
	valueObject(metadata, "annotations")["kustomize.toolkit.fluxcd.io/prune"] = "disabled"
	valueObject(metadata, "labels")["velero.io/exclude-from-backup"] = "true"
	return object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": metadata,
		"spec": object{
			"storageClassName": "longhorn-v2", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
			"resources": object{"requests": object{"storage": rustFSSize}},
		},
	}
}

func matchesRustFSStageClaim(claim object, r rustFSStageRecord) bool {
	return matchesRustFSClaimShape(claim, rustFSSize) &&
		text(claim, "metadata", "labels", rustFSStageLabel) == r.Run &&
		text(claim, "metadata", "annotations", rustFSStageOwner) == r.Run+":"+r.Source &&
		text(claim, "metadata", "labels", rustFSBackupExclude) == "true"
}

func matchesRustFSClaimShape(claim object, size string) bool {
	return recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", rustFSNamespace) &&
		text(claim, "metadata", "name") == rustFSTarget &&
		text(claim, "metadata", "annotations", "kustomize.toolkit.fluxcd.io/prune") == "disabled" &&
		value(claim, "metadata", "ownerReferences") == nil && providerRWOFilesystem(claim) &&
		text(claim, "spec", "storageClassName") == "longhorn-v2" &&
		text(claim, "spec", "resources", "requests", "storage") == size &&
		value(claim, "spec", "selector") == nil && value(claim, "spec", "volumeAttributesClassName") == nil &&
		value(claim, "spec", "dataSource") == nil && value(claim, "spec", "dataSourceRef") == nil
}

func rustFSStageProbe(r rustFSStageRecord) object {
	const verify = `set -eu
test "$(id -u)" = 10001
test "$(stat -c '%g' /destination)" = 10001
test -w /destination
entry=$(find /destination -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit)
test -z "$entry"
test ! -L /destination/lost+found
if test -e /destination/lost+found; then
  test -d /destination/lost+found
  recovered=$(find /destination/lost+found -mindepth 1 -maxdepth 1 -printf x -quit)
  test -z "$recovered"
fi
printf 'RUSTFS_V2_DESTINATION=READY\n'
sleep 180
`
	return emptyV2FilesystemProbe(rustFSStageMetadata(r, r.probeName()), r.Node, rustFSTarget,
		fleetDMMySQLImage, 10001, verify)
}
