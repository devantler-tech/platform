package main

import (
	"context"
	"strconv"
	"testing"
)

func TestClickHouseRequiresTheNativeProviderDiskAndAuthoritativeDetach(t *testing.T) {
	record := clickHouseCutoverFixture(t)
	binding := record.Rebind
	id, err := strconv.ParseUint(binding.ProviderID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	disk := object{
		"id": float64(id), "size": float64(35), "status": "available",
		"linux_device": "/dev/disk/by-id/scsi-0HC_Volume_" + binding.ProviderID,
		"assignee":     nil, "server": nil,
		"labels": object{"managed-by": "csi-driver", "pv-name": binding.OriginalPV.Name,
			"pvc-name": binding.OriginalClaim.Name, "pvc-namespace": corootClickHouseNamespace},
	}
	j := corootClickHouseCutoverJournal{record: record, client: client{
		readProviderVolume: func(_ context.Context, handle string) (object, error) {
			if handle != binding.ProviderID {
				t.Fatal("the read addressed a different provider disk")
			}
			return disk, nil
		},
	}}
	if err := j.verifyProviderDetached(t.Context()); err != nil {
		t.Fatal(err)
	}
	delete(disk, "assignee")
	if err := j.verifyProviderDetached(t.Context()); err == nil {
		t.Fatal("a legacy projection with no assignee cannot establish detachment")
	}
	disk["assignee"] = object{"type": "server", "id": float64(12)}
	if err := j.verifyProviderDetached(t.Context()); err == nil {
		t.Fatal("an assigned provider disk cannot establish detachment")
	}
	disk["assignee"] = nil
	valueObject(disk, "labels")["pvc-name"] = "foreign-claim"
	if err := j.verifyProviderDetached(t.Context()); err == nil {
		t.Fatal("the exact numeric provider ID must also match its claim ownership")
	}
}
