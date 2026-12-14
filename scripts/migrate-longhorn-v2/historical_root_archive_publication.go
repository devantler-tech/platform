package main

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

var errHistoricalRootPublication = errors.New("retained Longhorn snapshot archive publication is unverified")

const historicalRootStagedMarker = "HISTORICAL_ROOT_ARCHIVE="

var historicalRootStagedLine = regexp.MustCompile(
	`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z) HISTORICAL_ROOT_ARCHIVE=STAGED engine=v2 attachment=DETACHED run=([1-9][0-9]{0,18} binding_sha256=[a-f0-9]{64})$`,
)

var historicalRootReopenedLine = regexp.MustCompile(
	`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z) HISTORICAL_ROOT_ARCHIVE=REOPENED engine=v2 attachment=DETACHED run=([1-9][0-9]{0,18} binding_sha256=[a-f0-9]{64})$`,
)

type historicalRootStagedArchive struct {
	Destination historicalRootDestination
	Proof       historicalRootArchiveProof
	Receipt     benchmarkResource
}

func readHistoricalRootStagedArchive(ctx context.Context, c client, current, stageRun, stageSource string) (historicalRootStagedArchive, error) {
	var zero historicalRootStagedArchive
	if c.context != "admin@prod" || !validBenchmarkOwner(stageRun, current) {
		return zero, errHistoricalRootPublication
	}
	a, err := newReleasedV1ArchiveAssets(stageRun, stageSource, historicalRootArchiveWorker, historicalRootArchiveCapacity)
	if err != nil {
		return zero, errHistoricalRootPublication
	}
	stage, err := readFinishedWorkflowRun(ctx, c, stageRun, stageSource, false,
		func(path string) bool { return path == historicalRootArchiveWorkflow })
	if err != nil || stage.Attempt != 1 || stage.Conclusion != "success" ||
		verifyHistoricalRootReviewedRevision(ctx, c, current, stageSource,
			historicalRootArchiveWorkflow, "scripts/migrate-longhorn-v2/historical_root_archive_operation.go",
			"scripts/migrate-longhorn-v2/historical_root_archive_allocate.go",
			"scripts/migrate-longhorn-v2/historical_root_archive_receiver.sh") != nil {
		return zero, errHistoricalRootPublication
	}
	intent, err := c.get(ctx, "configmap", historicalRootArchiveSystem, historicalRootArchiveIntentName, false)
	if err != nil {
		return zero, errHistoricalRootPublication
	}
	proof, err := readHistoricalRootArchiveProof(ctx, c, current, text(intent, "data", "proof-run"), text(intent, "data", "proof-source"))
	if err != nil || !matchHistoricalRootArchiveIntent(intent, historicalRootArchiveIntent(a, proof)) {
		return zero, errHistoricalRootPublication
	}
	if err := proveHistoricalRootArchiveJob(ctx, c, stage, stageRun, proof.Binding, historicalRootStagedLine); err != nil {
		return zero, err
	}
	staged, err := c.get(ctx, "configmap", a.scope(), historicalRootStagedName, false)
	if err != nil {
		return zero, errHistoricalRootPublication
	}
	d, err := bindHistoricalRootStagedDestination(a, proof, benchmarkIdentity(intent), staged)
	if err != nil {
		return zero, err
	}
	return historicalRootStagedArchive{Destination: d, Proof: proof, Receipt: benchmarkIdentity(staged)}, nil
}

func bindHistoricalRootStagedDestination(a releasedV1ArchiveAssets, proof historicalRootArchiveProof,
	intent benchmarkResource, staged object,
) (historicalRootDestination, error) {
	ns := a.scope()
	policyName := text(a.isolation().denyPolicy(a.run, a.source, releasedV1ArchiveOwner), "metadata", "name")
	d := historicalRootDestination{
		Assets: a, Intent: intent,
		Namespace: benchmarkResource{Name: ns, UID: text(staged, "data", "namespace-uid")},
		Script:    benchmarkResource{Name: historicalRootArchiveScript, Namespace: ns, UID: text(staged, "data", "script-uid")},
		Pod:       benchmarkResource{Name: historicalRootArchivePod, Namespace: ns, UID: text(staged, "data", "pod-uid")},
		Claim:     benchmarkResource{Name: releasedV1ArchiveDestination, Namespace: ns, UID: text(staged, "data", "claim-uid")},
		PV:        benchmarkResource{Name: text(staged, "data", "pv-name"), UID: text(staged, "data", "pv-uid")},
		V2:        benchmarkResource{Name: text(staged, "data", "volume-name"), Namespace: historicalRootArchiveSystem, UID: text(staged, "data", "volume-uid")},
		Policy:    benchmarkResource{Name: policyName, Namespace: ns, UID: text(staged, "data", "policy-uid")},
	}
	if !proof.valid() || !matchHistoricalRootStageRecord(staged, d.stagedRecord(proof)) ||
		d.PV.Name != d.V2.Name || !benchmarkDynamicVolume.MatchString(d.PV.Name) {
		return historicalRootDestination{}, errHistoricalRootPublication
	}
	for _, resource := range []benchmarkResource{d.Intent, d.Namespace, d.Script, d.Pod, d.Claim, d.PV, d.V2, d.Policy} {
		if !isolationUID.MatchString(resource.UID) {
			return historicalRootDestination{}, errHistoricalRootPublication
		}
	}
	return d, nil
}

func matchHistoricalRootStageRecord(seen, desired object) bool {
	return recoveredNativeObject(seen, "v1", "ConfigMap", text(desired, "metadata", "namespace")) &&
		text(seen, "metadata", "name") == historicalRootStagedName &&
		text(seen, "metadata", "annotations", releasedV1ArchiveOwner) == text(desired, "metadata", "annotations", releasedV1ArchiveOwner) &&
		value(seen, "immutable") == true && value(seen, "binaryData") == nil &&
		reflect.DeepEqual(value(seen, "data"), value(desired, "data"))
}

func proveHistoricalRootArchiveJob(ctx context.Context, c client, stage finishedMigrationRun, run, binding string, verdictLine *regexp.Regexp) error {
	raw, err := c.run(ctx, nil, "gh", "api",
		"repos/devantler-tech/platform/actions/runs/"+run+"/attempts/1/jobs?per_page=100")
	if err != nil {
		return errHistoricalRootPublication
	}
	job, step, err := bindHistoricalRootJob(raw, stage, "Preserve the verified snapshot on Longhorn V2",
		"Require the confirmed first attempt on main", "Check out the reviewed revision", "Require current main",
		"Compile the archive and provenance verifiers", "Install verified Talos client", "Install the verified Kubernetes client",
		"Authenticate production and preserve the verified snapshot")
	if err != nil {
		return errHistoricalRootPublication
	}
	raw, err = c.run(ctx, nil, "gh", "api", "--allow-escape-sequences",
		"repos/devantler-tech/platform/actions/jobs/"+strconv.FormatInt(job, 10)+"/logs")
	if err != nil {
		return errHistoricalRootPublication
	}
	verdict, err := readHistoricalRootStepVerdict(raw, step, historicalRootStagedMarker, verdictLine)
	if err != nil || verdict != run+" binding_sha256="+binding {
		return errHistoricalRootPublication
	}
	return nil
}

type historicalRootPublishedArchive struct {
	historicalRootStagedArchive
	Publication benchmarkResource
	Run, Source string
}

func readHistoricalRootPublishedArchive(ctx context.Context, c client, current, publicationRun, publicationSource string) (historicalRootPublishedArchive, error) {
	var zero historicalRootPublishedArchive
	publication, err := readFinishedWorkflowRun(ctx, c, publicationRun, publicationSource, false,
		func(path string) bool { return path == historicalRootArchiveWorkflow })
	if err != nil || publication.Attempt != 1 || publication.Conclusion != "success" ||
		verifyHistoricalRootReviewedRevision(ctx, c, current, publicationSource,
			historicalRootArchiveWorkflow, "scripts/migrate-longhorn-v2/historical_root_archive_publish_run.go",
			"scripts/migrate-longhorn-v2/historical_root_archive_receiver.sh") != nil {
		return zero, errHistoricalRootPublication
	}
	intent, err := c.get(ctx, "configmap", historicalRootArchiveSystem, historicalRootArchiveIntentName, false)
	if err != nil {
		return zero, errHistoricalRootPublication
	}
	stageRun, stageSource, ok := strings.Cut(text(intent, "metadata", "annotations", releasedV1ArchiveOwner), ":")
	if !ok || stageRun == publicationRun {
		return zero, errHistoricalRootPublication
	}
	staged, err := readHistoricalRootStagedArchive(ctx, c, current, stageRun, stageSource)
	if err != nil {
		return zero, err
	}
	if err := proveHistoricalRootArchiveJob(ctx, c, publication, publicationRun, staged.Proof.Binding, historicalRootReopenedLine); err != nil {
		return zero, err
	}
	a := staged.Destination.Assets
	name := historicalRootReopenedName(publicationRun)
	record, err := c.get(ctx, "configmap", a.scope(), name, false)
	if err != nil {
		return zero, errHistoricalRootPublication
	}
	publisher, reader := text(record, "data", "publisher-pod-uid"), text(record, "data", "reader-pod-uid")
	if !isolationUID.MatchString(publisher) || !isolationUID.MatchString(reader) ||
		publisher == reader || publisher == staged.Destination.Pod.UID || reader == staged.Destination.Pod.UID ||
		!historicalRootReopenedMatches(record, staged.reopenedRecord(publicationRun, publicationSource, publisher, reader)) {
		return zero, errHistoricalRootPublication
	}
	return historicalRootPublishedArchive{
		historicalRootStagedArchive: staged, Publication: benchmarkIdentity(record), Run: publicationRun, Source: publicationSource,
	}, nil
}
