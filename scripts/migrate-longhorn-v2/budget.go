package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
)

func verifyBudgetSettings(ctx context.Context, c client) error {
	for name, expected := range map[string]string{"storage-over-provisioning-percentage": strconv.Itoa(longhornOverProvisioningPercent), "storage-minimal-available-percentage": strconv.Itoa(longhornMinimalAvailablePercent), "v2-data-engine": "true"} {
		setting, err := c.get(ctx, "settings.longhorn.io", "longhorn-system", name, false)
		if err != nil || text(setting, "value") != expected {
			return errors.New("live storage scheduling settings differ from the reviewed capacity budget")
		}
	}
	return nil
}

func verifyRebuildBudget(target string, s inventory) error {
	return verifyRawDiskBudget(target, s, permanentRawDiskGiB)
}

// A replacement member receives one copy of every V2 volume, as each
// surviving member already holds. V1 volumes live on the permanent workers'
// disks and are not counted. Logical sizes may use Longhorn's reviewed
// over-provisioning; written data keeps the 25% free-space floor. The
// migration budgets above stay at one disk's worth of logical size. An
// inventory with no V2 volume yet leaves nothing to rebuild; only an empty
// inventory is missing evidence.
func verifyReplacementBudget(s inventory) error {
	if len(s.volumes) == 0 {
		return errors.New("complete storage capacity evidence is required")
	}
	v2 := s
	v2.volumes = slices.DeleteFunc(slices.Clone(s.volumes), func(v object) bool { return text(v, "spec", "dataEngine") != "v2" })
	if len(v2.volumes) == 0 {
		return nil
	}
	return verifyRawDiskBudgetAt("", v2, stagingRawDiskGiB, longhornOverProvisioningPercent)
}

func verifyRawDiskBudget(target string, s inventory, rawGiB uint64) error {
	return verifyRawDiskBudgetAt(target, s, rawGiB, 100)
}

func verifyRawDiskBudgetAt(target string, s inventory, rawGiB, logicalPercent uint64) error {
	const gib = uint64(1024 * 1024 * 1024)
	var logical, actual uint64
	if len(s.volumes) == 0 {
		return errors.New("complete storage capacity evidence is required")
	}
	for _, v := range s.volumes {
		if target == "prod-worker-3" && text(v, "spec", "dataEngine") != "v2" {
			return errors.New("the last V1 worker cannot be rebuilt while any V1 volume remains")
		}
		size, err := strconv.ParseUint(text(v, "spec", "size"), 10, 64)
		if err != nil || size == 0 || size > rawGiB*gib {
			return errors.New("volume logical size is unknown or outside the raw-disk budget")
		}
		// Unlike spec.size, status.actualSize is a JSON number.
		measured, ok := value(v, "status", "actualSize").(float64)
		if !ok || measured < 0 || measured > float64(rawGiB*gib) {
			return errors.New("volume actual size is unknown or outside the raw-disk budget")
		}
		used := uint64(measured)
		logical += size
		actual += used
		// 4 GiB disk reserve, 2 GiB metadata margin,
		// and one 4 GiB disposable canary or benchmark at a time. Actual data
		// must additionally leave the current 25% minimum free-space margin.
		if logical > (rawGiB-4-2-4)*gib*logicalPercent/100 || actual > (rawGiB*75/100-4-2-4)*gib {
			return errors.New("current volumes leave insufficient raw-disk and canary headroom")
		}
	}
	return nil
}
