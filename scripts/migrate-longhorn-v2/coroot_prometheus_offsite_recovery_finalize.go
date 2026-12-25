package main

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

func recoverCorootPrometheusReplay(ctx context.Context, c client, artifact string) error {
	request, err := authorizeCorootPrometheusReplayRecovery(os.Getenv)
	if err != nil {
		return err
	}
	source := os.Getenv("GITHUB_SHA")
	j, err := readInterruptedCorootPrometheusReplay(ctx, c, request)
	if err != nil {
		return err
	}
	a := j.Attempt
	helper := "docker.io/velero/velero@sha256:" + a.HelperDigest
	assets, err := corootPrometheusOffsiteAssets(a.Run, a.Observation.Archive, helper)
	if err != nil {
		return err
	}
	if err := verifyCorootPrometheusRecoverySource(ctx, c, j, source, artifact); err != nil {
		return err
	}
	if err := j.bindCorootPrometheusReplayRetirement(ctx, c, source, assets); err != nil {
		return err
	}
	if err := j.verifyCorootPrometheusReplayTransfersStopped(ctx, c, assets); err != nil {
		return err
	}
	if err := j.retireCorootPrometheusRecoveryStorage(ctx, c, source, assets); err != nil {
		return err
	}
	if err := j.retireCorootPrometheusRecoveryControls(ctx, c, source, assets); err != nil {
		return err
	}
	if err := verifyCorootPrometheusRecoverySource(ctx, c, j, source, artifact); err != nil {
		return err
	}
	if err := c.verifyCorootPrometheusReplayScopeAfterRetirement(ctx, a.Run); err != nil {
		return err
	}
	if j.Attempt.Retirement.Complete {
		return nil
	}
	next := j.Attempt
	completed := *next.Retirement
	completed.Complete = true
	next.Retirement = &completed
	return j.replace(ctx, c, source, next)
}

func verifyCorootPrometheusRecoverySource(
	ctx context.Context, c client, j corootPrometheusReplayJournalState, source, artifact string,
) error {
	current, err := readCorootPrometheusSource(ctx, c)
	if err != nil || current != j.Attempt.Observation.Original || sourceCurrent(ctx, c.run, source) != nil {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	return c.verifyStorageMigrationRelease(ctx, artifact)
}

func (j corootPrometheusReplayJournalState) retireCorootPrometheusRecoveryControls(
	ctx context.Context, c client, source string, assets filesystemReplayManifests,
) error {
	a := j.Attempt
	ns := corootPrometheusReplayPrefix + a.Run
	name := text(assets.modifiers, "metadata", "name")
	current, err := c.get(ctx, "configmap", "velero", name, true)
	if err != nil {
		return err
	}
	if current != nil {
		if !corootPrometheusReplayAssetMatches(current, assets.modifiers, a.asset("modifiers"), a.Run) {
			return errCorootPrometheusOffsiteArchive
		}
		if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/velero/configmaps/"+name, current); err != nil {
			return err
		}
	}
	namespace, err := c.get(ctx, "namespace", "", ns, true)
	if err != nil || namespace != nil && benchmarkIdentity(namespace) != a.asset("namespace") {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	if namespace != nil && value(namespace, "metadata", "deletionTimestamp") == nil {
		network := a.asset("network")
		if network.UID == "" {
			network.Namespace = ns
		}
		direct, err := readEmptyFilesystemReplayNamespace(ctx, c, a.Run, a.Run, a.asset("namespace"), network, assets.namespace,
			namespaceinventory.ObserveCorootPrometheusReplay, errCorootPrometheusOffsiteArchive)
		if err != nil {
			return err
		}
		if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/"+ns, direct); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		pending, err := c.get(ctx, "namespace", "", ns, true)
		if err != nil || pending != nil {
			return errors.Join(err, errCorootPrometheusOffsiteArchive)
		}
		return nil
	}); err != nil {
		return err
	}
	helper := "docker.io/velero/velero@sha256:" + a.HelperDigest
	policy, err := corootPrometheusReplayFence(a.Run, a.Observation.Archive, helper, a.Executor)
	if err != nil {
		return err
	}
	receipt := benchmarkFenceReceipt{PolicyUID: a.asset("policy").UID, BindingUID: a.asset("binding").UID}
	return c.removeCorootPrometheusFence(ctx, source, policy, receipt, errCorootPrometheusOffsiteArchive)
}
