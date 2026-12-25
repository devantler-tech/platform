package main

import (
	"strconv"
	"strings"
	"testing"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

func TestHistoricalRootProofOnlyReadsTheCommittedReplicaPlacement(t *testing.T) {
	source, engine, snapshot, replicas, nodes := detachedV1ReplicaSnapshotFixture()
	created := text(snapshot, "status", "creationTime")
	valueObject(source.pv, "spec", "csi")["fsType"] = "ext4"
	valueObject(source.pv, "spec", "capacity")["storage"] = "2Gi"
	valueObject(source.volume, "spec")["size"] = "2147483648"
	valueObject(snapshot, "status")["restoreSize"] = float64(longhorninventory.HistoricalRootBytes)
	fields := append(historicalLookupFields(snapshot), text(source.volume, "metadata", "uid"), created)
	for i := range replicas {
		address := "10.0.99." + strconv.Itoa(4+i)
		valueObject(replicas[i], "spec")["volumeSize"] = "2147483648"
		valueObject(nodes[i], "status")["addresses"] = []any{object{"type": "InternalIP", "address": address}}
		fields = append(fields, text(replicas[i], "metadata", "uid"), text(nodes[i], "metadata", "uid"), address,
			text(replicas[i], "spec", "diskID"), text(replicas[i], "spec", "dataDirectoryName"))
	}
	pin := historicalCommitment(fields...)
	bind := func() (historicalRootTargets, error) {
		return bindHistoricalRootProof(source, []object{engine}, snapshot, replicas, nodes, pin)
	}
	targets, err := bind()
	if err != nil || targets.Copies[0].Address != "10.0.99.4" || targets.Copies[1].Address != "10.0.99.5" {
		t.Fatalf("expected committed copies: %v", err)
	}

	expected := strings.Repeat("a", 64)
	reads := 0
	read := func(target historicalRootTarget) (string, error) {
		if reads >= 2 || target != targets.Copies[reads] {
			t.Fatal("read an unselected replica")
		}
		reads++
		return expected, nil
	}
	if digest, err := compareHistoricalRootCopies(bind, read); err != nil || digest != expected || reads != 2 {
		t.Fatalf("replica agreement = %s, error = %v, reads = %d", digest, err, reads)
	}

	valueObject(nodes[1], "status")["addresses"] = []any{object{"type": "InternalIP", "address": "10.0.99.17"}}
	reads = 0
	if _, err := compareHistoricalRootCopies(bind, read); err == nil || reads != 0 {
		t.Fatal("read a payload after its authorized placement changed")
	}
}

func TestHistoricalRootProofRequiresAgreementAndStablePlacement(t *testing.T) {
	var targets historicalRootTargets
	first := strings.Repeat("a", 64)
	second := strings.Repeat("b", 64)
	for _, drift := range []bool{false, true} {
		binds, reads := 0, 0
		bind := func() (historicalRootTargets, error) {
			binds++
			if drift && binds == 2 {
				changed := targets
				changed.Copies[0].File.Boot = "changed"
				return changed, nil
			}
			return targets, nil
		}
		read := func(historicalRootTarget) (string, error) {
			reads++
			if reads == 1 {
				return first, nil
			}
			return second, nil
		}
		digest, err := compareHistoricalRootCopies(bind, read)
		if digest != "" || err == nil || (drift && reads != 1) || (!drift && reads != 2) {
			t.Fatalf("unsafe proof reported success: drift=%t reads=%d error=%v", drift, reads, err)
		}
	}
}
