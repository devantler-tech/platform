package main

import (
	"context"
	"errors"
	"slices"
)

type corootPrometheusReplayRetirement struct {
	Pod, PV, Volume benchmarkResource
	Complete        bool
}

func (r corootPrometheusReplayRetirement) valid(a corootPrometheusReplayAttempt) bool {
	empty := benchmarkResource{}
	claim, restore := a.asset("claim"), a.asset("restore")
	namespace := corootPrometheusReplayPrefix + a.Run
	if r.Pod != empty && (restore == empty || claim == empty ||
		!stageResourceMatches(r.Pod, a.Observation.Archive.Pod.Name, namespace) || r.Pod.UID == a.Observation.Original.Pod.UID) {
		return false
	}
	if r.PV == empty && r.Volume == empty {
		return true
	}
	return claim != empty && stageResourceMatches(r.PV, "pvc-"+claim.UID, "") &&
		stageResourceMatches(r.Volume, r.PV.Name, "longhorn-system") &&
		r.PV.Name != a.Observation.Original.Volume.PV && r.PV.UID != a.Observation.Original.Volume.PVUID &&
		r.PV.UID != r.Volume.UID && r.PV.UID != claim.UID && r.Volume.UID != claim.UID
}

func (j *corootPrometheusReplayJournalState) bindCorootPrometheusReplayRetirement(
	ctx context.Context, c client, currentSource string, assets filesystemReplayManifests,
) error {
	if j.Attempt.Retirement != nil {
		return nil
	}
	next := j.Attempt
	if next.Pending != "" {
		expected, err := next.expectedAssets()
		if err != nil || len(next.Assets) >= len(expected) {
			return errors.Join(err, errCorootPrometheusOffsiteArchive)
		}
		asset := expected[len(next.Assets)]
		current, err := c.get(ctx, asset.resource, text(asset.desired, "metadata", "namespace"), text(asset.desired, "metadata", "name"), true)
		if err != nil {
			return err
		}
		if current != nil {
			id := benchmarkIdentity(current)
			if id.UID == j.ID.UID || !corootPrometheusReplayAssetMatches(current, asset.desired, id, next.Run) {
				return errCorootPrometheusOffsiteArchive
			}
			next.Assets = append(slices.Clone(next.Assets), id)
		}
		next.Pending = ""
	}
	candidate := corootPrometheusReplayJournalState{ID: j.ID, Attempt: next}
	if err := candidate.verifyCorootPrometheusReplayTransfersStopped(ctx, c, assets); err != nil {
		return err
	}
	retirement, err := candidate.readCorootPrometheusReplayRetirement(ctx, c, assets)
	if err != nil {
		return err
	}
	next.Retirement = &retirement
	return j.replace(ctx, c, currentSource, next)
}

func (j corootPrometheusReplayJournalState) verifyCorootPrometheusReplayTransfersStopped(
	ctx context.Context, c client, assets filesystemReplayManifests,
) error {
	run := j.Attempt.Run
	restore, err := c.get(ctx, "restores.velero.io", "velero", corootPrometheusReplayPrefix+run, true)
	if err != nil {
		return err
	}
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil {
		return err
	}
	return checkCorootPrometheusReplayTransfersStopped(j, restore, assets.restore, j.Attempt.asset("restore"), transfers)
}
