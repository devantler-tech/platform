package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func corootClickHouseCopyConfirmation(before corootClickHouseSourceSet, ordinal int) (string, error) {
	if ordinal < 0 || ordinal >= len(before.Members) || before.Controller.Name != corootClickHouseController ||
		before.Controller.Namespace != corootClickHouseNamespace || !isolationUID.MatchString(before.Controller.UID) ||
		before.Generation < 1 || before.Revision == "" {
		return "", errCorootClickHouseStorage
	}
	if !corootClickHouseMembersIndependent(before.Members) || before.Members[ordinal].V2 != (corootClickHouseV2Binding{}) {
		return "", errCorootClickHouseStorage
	}
	for index, member := range before.Members {
		name := fmt.Sprintf("%s-%d", corootClickHouseController, index)
		started, startErr := time.Parse(time.RFC3339Nano, member.Process.StartedAt)
		if !stageResourceMatches(member.Pod, name, corootClickHouseNamespace) || !kubeNamespace.MatchString(member.Node) ||
			!postgresContainerID.MatchString(member.Process.Container) || startErr != nil || started.IsZero() {
			return "", errCorootClickHouseStorage
		}
		if member.V2 != (corootClickHouseV2Binding{}) {
			if member.Volume != (providerVolumeClaim{}) || member.ExpandedGiB != 0 || !member.V2.valid(name, index) {
				return "", errCorootClickHouseStorage
			}
			continue
		}
		volume := member.Volume
		capacity := uint64(corootClickHouseSourceGiB)
		if member.ExpandedGiB != 0 {
			if index != 0 || member.ExpandedGiB <= capacity || member.ExpandedGiB > corootClickHouseMaximumGiB {
				return "", errCorootClickHouseStorage
			}
			capacity = member.ExpandedGiB
		}
		provider, providerErr := strconv.ParseUint(volume.Handle, 10, 64)
		if volume.Namespace != corootClickHouseNamespace || volume.Claim != "data-"+name ||
			!isolationUID.MatchString(volume.ClaimUID) || !isolationUID.MatchString(volume.PVUID) ||
			volume.PV == "" || volume.RequestedBytes != capacity*recoveryGiB || providerErr != nil || provider == 0 ||
			strconv.FormatUint(provider, 10) != volume.Handle {
			return "", errCorootClickHouseStorage
		}
	}
	encoded, err := json.Marshal(struct {
		Version, Member int
		Before          corootClickHouseSourceSet
	}{Version: 1, Member: ordinal, Before: before})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func (v corootClickHouseV2Binding) valid(pod string, ordinal int) bool {
	dynamicID, named := strings.CutPrefix(v.PV.Name, "pvc-")
	return stageResourceMatches(v.Claim, "data-"+pod, corootClickHouseNamespace) &&
		named && isolationUID.MatchString(dynamicID) && v.PV.Namespace == "" && isolationUID.MatchString(v.PV.UID) &&
		stageResourceMatches(v.Volume, v.PV.Name, "longhorn-system") && v.PV.UID != v.Volume.UID &&
		stageResourceMatches(v.Cutover, "longhorn-v2-coroot-clickhouse-cutover-"+strconv.Itoa(ordinal), "longhorn-system")
}

func corootClickHouseMembersIndependent(members [2]corootClickHouseSource) bool {
	first, second := members[0], members[1]
	firstClaim, firstPV, firstBackend := first.storageKeys()
	secondClaim, secondPV, secondBackend := second.storageKeys()
	return first.Node != second.Node && first.Pod.UID != second.Pod.UID &&
		firstClaim != secondClaim && firstPV != secondPV && firstBackend != secondBackend
}

func (m corootClickHouseSource) storageKeys() (claimUID, pvUID, backend string) {
	if m.V2 != (corootClickHouseV2Binding{}) {
		return m.V2.Claim.UID, m.V2.PV.UID, m.V2.Volume.Name
	}
	return m.Volume.ClaimUID, m.Volume.PVUID, m.Volume.Handle
}

func sameCorootClickHouseStorage(current, expected corootClickHouseSource) bool {
	if current.V2 != expected.V2 {
		return false
	}
	return providerRetentionDigest(current.Volume) == providerRetentionDigest(expected.Volume)
}
