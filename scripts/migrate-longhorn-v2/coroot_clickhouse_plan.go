package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

func corootClickHouseCopyConfirmation(before corootClickHouseSourceSet, ordinal int) (string, error) {
	if ordinal < 0 || ordinal >= len(before.Members) || before.Controller.Name != corootClickHouseController ||
		before.Controller.Namespace != corootClickHouseNamespace || !isolationUID.MatchString(before.Controller.UID) ||
		before.Generation < 1 || before.Revision == "" {
		return "", errCorootClickHouseStorage
	}
	first, second := before.Members[0], before.Members[1]
	if first.Node == second.Node || first.Pod.UID == second.Pod.UID ||
		first.Volume.ClaimUID == second.Volume.ClaimUID || first.Volume.PVUID == second.Volume.PVUID ||
		first.Volume.Handle == second.Volume.Handle {
		return "", errCorootClickHouseStorage
	}
	for index, member := range before.Members {
		name := fmt.Sprintf("%s-%d", corootClickHouseController, index)
		volume := member.Volume
		capacity := uint64(corootClickHouseSourceGiB)
		if member.ExpandedGiB != 0 {
			if index != 0 || member.ExpandedGiB <= capacity || member.ExpandedGiB > corootClickHouseMaximumGiB {
				return "", errCorootClickHouseStorage
			}
			capacity = member.ExpandedGiB
		}
		provider, providerErr := strconv.ParseUint(volume.Handle, 10, 64)
		started, startErr := time.Parse(time.RFC3339Nano, member.Process.StartedAt)
		if member.Pod.Name != name || member.Pod.Namespace != corootClickHouseNamespace ||
			!isolationUID.MatchString(member.Pod.UID) || !kubeNamespace.MatchString(member.Node) ||
			volume.Namespace != corootClickHouseNamespace || volume.Claim != "data-"+name ||
			!isolationUID.MatchString(volume.ClaimUID) || !isolationUID.MatchString(volume.PVUID) ||
			volume.PV == "" || volume.RequestedBytes != capacity*recoveryGiB || providerErr != nil || provider == 0 ||
			strconv.FormatUint(provider, 10) != volume.Handle || !postgresContainerID.MatchString(member.Process.Container) ||
			startErr != nil || started.IsZero() {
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
