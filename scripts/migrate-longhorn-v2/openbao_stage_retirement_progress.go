package main

type openBaoStageRetirementPhase string

const (
	openBaoStageRetirementGuarded openBaoStageRetirementPhase = "admission-guarded"
	openBaoStageReclaimRequested  openBaoStageRetirementPhase = "reclaim-policy-requested"
	openBaoStageRemovalRequested  openBaoStageRetirementPhase = "claim-removal-requested"
	openBaoStageRetired           openBaoStageRetirementPhase = "retired"
)

type openBaoStageRetirementProgress struct {
	ArchiveRun, ServingRun string
	Target                 openBaoStorageRebind
	Phase                  openBaoStageRetirementPhase
}

func canAdvanceOpenBaoStageRetirement(before, after openBaoStageRetirementProgress) bool {
	if !before.Target.valid() || before.ArchiveRun != before.Target.Run ||
		!recoveryRun.MatchString(before.ServingRun) || before.ArchiveRun == before.ServingRun {
		return false
	}
	expected := before
	switch before.Phase {
	case openBaoStageRetirementGuarded:
		expected.Phase = openBaoStageReclaimRequested
	case openBaoStageReclaimRequested:
		expected.Phase = openBaoStageRemovalRequested
	case openBaoStageRemovalRequested:
		expected.Phase = openBaoStageRetired
	default:
		return false
	}
	return expected == after
}
