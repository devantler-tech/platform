package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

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

func (j *corootApplicationCutoverJournal) verifyFencesReady(ctx context.Context) error {
	if j.record.Phase != "claim-binding-created" {
		return errCorootApplicationCutover
	}
	if err := j.proveFences(ctx); err != nil {
		return err
	}
	next := j.record
	next.Phase = "fences-ready"
	return j.advance(ctx, next)
}

func (j corootApplicationCutoverJournal) proveFences(ctx context.Context) error {
	r := j.record
	if !r.valid() || r.PodFence.BindingUID == "" || r.ClaimFence.BindingUID == "" {
		return errCorootApplicationCutover
	}
	executor, err := corootKeeperFenceUser(ctx, j.client)
	if err != nil || executor != r.Executor {
		return errors.Join(err, errCorootApplicationCutover)
	}
	if _, err := j.read(ctx, r); err != nil {
		return err
	}
	pod, claim, err := corootApplicationCutoverFences(r.Stage, r.Run, r.Source, executor)
	if err != nil {
		return err
	}
	original, staged := r.Stage.Before.Members[r.Stage.Ordinal].Source.Claim, r.Stage.Claim.Name
	const sourceProbe, stagedProbe = "coroot-app-source-fence-probe", "coroot-app-staged-fence-probe"
	originalPod, stagedPod := keeperPodProbe(original), keeperPodProbe(staged)
	valueObject(originalPod, "metadata")["name"], valueObject(stagedPod, "metadata")["name"] = sourceProbe, stagedProbe
	for _, witness := range []struct {
		policy, probe          object
		receipt                benchmarkFenceReceipt
		resource, name, denial string
	}{
		{pod, originalPod, r.PodFence, "pods", sourceProbe, corootApplicationPodFenceMessage},
		{pod, stagedPod, r.PodFence, "pods", stagedProbe, corootApplicationPodFenceMessage},
		{claim, keeperClaimProbe(original), r.ClaimFence, "persistentvolumeclaims", original, corootApplicationClaimFenceMessage},
		{claim, keeperClaimProbe(staged), r.ClaimFence, "persistentvolumeclaims", staged, corootApplicationClaimFenceMessage},
	} {
		name := text(witness.policy, "metadata", "name")
		apiPath := "/api/v1/namespaces/" + corootApplicationNamespace + "/" + witness.resource
		err := waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
			return proveReferenceFenceOnServingAPIs(ctx, j.client, r.AttemptSource, "", witness.policy, witness.receipt,
				func(ctx context.Context, c *http.Client, endpoint *url.URL) error {
					code, raw, err := benchmarkAdmissionRequest(ctx, c, endpoint, apiPath, http.MethodPost, "application/json", witness.probe)
					if err != nil {
						return err
					}
					if !benchmarkDenialMatches(code, raw, "", witness.resource, witness.name, name, name, witness.denial) {
						return fmt.Errorf("a serving API did not prove the Coroot application %s fence (HTTP %d)", witness.resource, code)
					}
					return nil
				})
		})
		if err != nil {
			return errors.Join(err, errCorootApplicationCutover)
		}
	}
	return nil
}
