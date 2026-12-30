package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/devantler-tech/platform/internal/longhorninventory"
	"github.com/devantler-tech/platform/internal/longhornmigration"
)

const retainedFixtureStage = "12345678-1234-4234-8234-000000000090"

type retainingFixture struct {
	*unusedPreparationFixture
	closed, uncertainClose, changedExtent bool
	unconfigured, uncertainStage          bool
	foreignStageConfig, extraConfig       bool
	closes, reopens, stageWrites          int
}

type retainingReader struct {
	*unusedParentReaderFixture
	fixture *retainingFixture
}

func (r *retainingReader) ListRetainedBlockLayout(_ context.Context, closed bool) (longhorninventory.BlockLayoutReport, longhorninventory.RetainedLayoutIdentity, error) {
	f := r.fixture
	if closed != f.closed {
		return longhorninventory.BlockLayoutReport{}, longhorninventory.RetainedLayoutIdentity{}, errInventory
	}
	report := longhorninventory.BlockLayoutReport{RawExtentObserved: true, VolumeStatuses: 3, DiscoveredVolumes: 4,
		EphemeralPhase: "ready", EphemeralSizeBytes: 197 << 30, EphemeralLUKS2: true, EphemeralLockedToState: true,
		EphemeralNodeIDOnly: true, Digest: strings.Repeat("a", 64)}
	identity := longhorninventory.RetainedLayoutIdentity{
		PartitionUUID: "12345678-1234-4234-8234-000000000080", ExtentDigest: strings.Repeat("b", 64),
		StageStatusPresent: !f.unconfigured, EphemeralUUID: journalFixture().EphemeralUUID,
	}
	if f.base.postReset {
		identity.EphemeralUUID, identity.StagePartitionUUID = "recovered-ephemeral", retainedFixtureStage
		report.EphemeralSizeBytes = 42 << 30
	}
	if f.changedExtent {
		identity.ExtentDigest = strings.Repeat("c", 64)
	}
	return report, identity, nil
}

func retainingPreparationAPI(t *testing.T) (*retainingFixture, temporaryPreparation) {
	t.Helper()
	ordinary, p := unusedPreparationAPI(t)
	f := &retainingFixture{unusedPreparationFixture: ordinary}
	f.base.node, f.base.storage = f.base.s.nodes[5], f.base.s.storageNodes[5]
	p.target, p.name, p.temporarySelection = text(f.base.node, "metadata", "name"), "longhorn-v2-prepare-temporary-v2-1", "temporary-v2-1"
	p.staging, p.c.run = true, f.run
	p.reader = func(_ context.Context, address string) (nativeReplicaReader, func() error, error) {
		if address != "10.0.99.9" {
			t.Fatal("retaining preparation selected another host")
		}
		f.nativeCalls++
		boot := text(f.base.node, "status", "nodeInfo", "bootID")
		return &retainingReader{&unusedParentReaderFixture{temporaryNativeReader: temporaryNativeReader{boot: boot}, mode: "cache directories only"}, f}, func() error { return nil }, nil
	}
	return f, p
}

func (f *retainingFixture) run(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if program != "talosctl" || len(args) < 2 {
		return f.unusedPreparationFixture.run(ctx, input, program, args...)
	}
	if args[0] != "--nodes=10.0.99.9" {
		f.base.t.Fatal("retaining preparation reached an unrelated host")
	}
	switch {
	case args[1] == "patch":
		var j journal
		if len(args) != 5 || args[2] != "machineconfig" || args[3] != "--mode=no-reboot" ||
			json.Unmarshal([]byte(text(f.base.cm, "data", "record")), &j) != nil || j.Schema != 3 ||
			value(f.base.node, "spec", "unschedulable") != true {
			f.base.t.Fatal("layout mutation lacked its original cordon, journal or host")
		}
		switch args[4] {
		case "--patch=" + closeRetainedRawConfig:
			if f.closed || f.base.postReset || j.Phase != "draining" {
				f.base.t.Fatal("unsafe old mapper closure")
			}
			f.closed = true
			f.closes++
			if f.uncertainClose {
				return nil, errors.New("closure accepted but response lost")
			}
		case "--patch=@scripts/migrate-longhorn-v2/retained-longhorn-layout.yaml":
			if !f.closed || !f.base.postReset || j.Phase != "reset-requested" {
				f.base.t.Fatal("old mapper reopened before verified recovery")
			}
			f.closed = false
			f.reopens++
		default:
			if !strings.HasPrefix(args[4], "--patch=") || !strings.Contains(args[4], "name: longhorn-stage") ||
				!strings.Contains(args[4], "maxSize: 44GiB") || !strings.Contains(args[4], "lockToState: true") ||
				f.closed || !f.unconfigured || f.base.postReset || j.Phase != "draining" {
				f.base.t.Fatal("unexpected or unsafe staging layout mutation")
			}
			f.unconfigured = false
			f.stageWrites++
			if f.uncertainStage {
				return nil, errors.New("stage applied but response lost")
			}
		}
		return nil, nil
	case args[1] == "reset":
		want := []string{"--nodes=10.0.99.9", "reset", "--system-labels-to-wipe=EPHEMERAL", "--reboot", "--graceful=true", "--wait", "--timeout=15m"}
		var j journal
		if !reflect.DeepEqual(args, want) || json.Unmarshal([]byte(text(f.base.cm, "data", "record")), &j) != nil ||
			j.Schema != 3 || j.Phase != "reset-requested" || !f.closed || f.base.resets != 0 {
			f.base.t.Fatal("reset did not preserve both old partitions or preceded durable intent")
		}
		f.base.resets++
		f.base.postReset = true
		valueObject(f.base.node, "status", "nodeInfo")["bootID"] = "12345678-1234-4234-8234-000000000099"
		return nil, errors.New("reset accepted but response lost")
	case (len(args) == 4 || len(args) == 5) && args[2] == "volumeconfig":
		raw, ephemeral := desiredConfigFixture()
		if !f.unconfigured {
			spec := valueObject(ephemeral, "spec", "provisioning", "partitionSpec")
			spec["maxSize"], spec["negativeMaxSize"] = float64(44<<30), false
		}
		stage, _ := desiredConfigFixture()
		stage["metadata"].(object)["id"] = longhornmigration.RetainedStageRawID
		spec := valueObject(stage, "spec", "provisioning", "partitionSpec")
		spec["minSize"], spec["maxSize"] = float64(144<<30), float64(144<<30)
		if len(args) == 4 {
			configs := []object{ephemeral}
			if !f.closed {
				configs = append(configs, raw)
			}
			if !f.unconfigured || f.foreignStageConfig {
				configs = append(configs, stage)
			}
			if f.extraConfig {
				foreign, _ := desiredConfigFixture()
				foreign["metadata"].(object)["id"] = "r-unreviewed"
				configs = append(configs, foreign)
			}
			var output []byte
			for _, config := range configs {
				metadata := config["metadata"].(object)
				metadata["type"], metadata["namespace"], metadata["phase"] = "VolumeConfigs.block.talos.dev", "runtime", "running"
				data, err := json.Marshal(config)
				if err != nil {
					return nil, err
				}
				output = append(append(output, data...), '\n')
			}
			return output, nil
		}
		switch args[3] {
		case longhornmigration.RetainedStageRawID:
			if f.unconfigured && !f.foreignStageConfig {
				return nil, errInventory
			}
			return json.Marshal(stage)
		case "EPHEMERAL":
			return json.Marshal(ephemeral)
		case "r-longhorn":
			if f.closed {
				return nil, errInventory
			}
			return json.Marshal(raw)
		}
	}
	return f.unusedPreparationFixture.run(ctx, input, program, args...)
}

func TestRetainingPreparationStagesOriginalLayoutBeforeClosingItsMapper(t *testing.T) {
	f, p := retainingPreparationAPI(t)
	f.unconfigured, f.uncertainStage = true, true
	if err := p.prepare(t.Context()); err == nil || f.stageWrites != 1 || f.closes != 0 || f.base.resets != 0 || p.j.Phase != "draining" {
		t.Fatal("an uncertain staging write did not stop before closing the mapper", err)
	}
	if err := p.prepare(t.Context()); err != nil || f.stageWrites != 1 || f.closes != 1 || f.base.resets != 1 || f.reopens != 1 || p.j.Phase != "prepared" {
		t.Fatal("readback did not allow recovery without repeating the staging write", err)
	}
}

func TestRetainingPreparationDoesNotOverwriteExistingUnqualifiedStageConfig(t *testing.T) {
	f, p := retainingPreparationAPI(t)
	f.unconfigured, f.foreignStageConfig = true, true
	if err := p.prepare(t.Context()); err == nil || f.stageWrites != 0 || f.closes != 0 || f.base.resets != 0 {
		t.Fatal("an existing unqualified stage configuration allowed host writes", err)
	}
}

func TestRetainingPreparationRefusesOtherRawVolumeConfig(t *testing.T) {
	f, p := retainingPreparationAPI(t)
	f.extraConfig = true
	if err := p.prepare(t.Context()); err == nil || f.stageWrites != 0 || f.closes != 0 || f.base.resets != 0 {
		t.Fatal("a foreign declaration with no physical partition allowed host writes", err)
	}
}

func TestRetainingPreparationRecoversAnUncertainCloseAndNeverReplaysReset(t *testing.T) {
	f, p := retainingPreparationAPI(t)
	f.uncertainClose = true
	if err := p.prepare(t.Context()); err == nil || f.closes != 1 || f.base.resets != 0 || p.j.Phase != "draining" {
		t.Fatal("uncertain closure reached a reset", err)
	}
	if err := p.prepare(t.Context()); err != nil || f.closes != 1 || f.base.resets != 1 || f.reopens != 1 ||
		p.j.Phase != "prepared" || p.j.PreparedRawUUID != retainedFixtureStage || !unusedStorageFenced(f.base.storage) {
		t.Fatalf("preserving recovery failed: phase=%s closes=%d resets=%d reopens=%d: %v", p.j.Phase, f.closes, f.base.resets, f.reopens, err)
	}
	if err := p.prepare(t.Context()); err != nil || f.base.resets != 1 || f.closes != 1 || f.reopens != 1 {
		t.Fatal("a completed preparation replayed a host write", err)
	}
	f.changedExtent = true
	if err := p.prepare(t.Context()); err == nil || f.base.resets != 1 {
		t.Fatal("a changed retained extent qualified or replayed reset")
	}
}
