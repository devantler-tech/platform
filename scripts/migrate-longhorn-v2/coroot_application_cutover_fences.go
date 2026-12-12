package main

import "strings"

const (
	corootApplicationPodFenceMessage   = "This Coroot application member is fenced during its storage migration"
	corootApplicationClaimFenceMessage = "This Coroot application claim can only bind to its prepared Longhorn V2 volume"
)

func corootApplicationCutoverFences(stage corootApplicationStageRecord, run, source, executor string) (object, object, error) {
	claim, err := corootApplicationCopySource(stage, run, source)
	if err != nil || !validCorootClickHouseFenceUser(executor) {
		return nil, nil, errCorootApplicationStage
	}
	member := strings.TrimPrefix(claim, "data-")
	owner := run + ":" + source
	pod := corootAdmissionFence("lh-coroot-app-pod-"+run, corootApplicationCopyOwner, owner, "pods",
		corootStagedCopyPodExpression(member, claim, stage.Claim.Name, corootApplicationCopyPodPrefix+run, executor),
		corootApplicationPodFenceMessage)
	pvc := corootAdmissionFence("lh-coroot-app-pvc-"+run, corootApplicationCopyOwner, owner, "persistentvolumeclaims",
		corootStagedCopyClaimExpression(claim, stage.Claim.Name, stage.PV.Name, executor),
		corootApplicationClaimFenceMessage)
	return pod, pvc, nil
}
