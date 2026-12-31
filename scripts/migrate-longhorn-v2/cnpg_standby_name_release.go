package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"
)

const (
	recoverUmamiStandbyNameOperation = "recover-umami-standby-name"
	umamiNameFencePending            = "name-fence-requested"
	umamiNameFenced                  = "name-fenced"
	umamiJoinDeletePending           = "stale-join-release-requested"
	umamiClaimDeletePending          = "claim-name-release-requested"
	umamiNameOriginalPreserved       = "claim-name-released"
)

type umamiStandbyNameRelease struct {
	Owner    umamiReplacementOwner
	Join     benchmarkResource
	Fence    benchmarkFenceReceipt
	Executor *umamiReplacementOwner `json:",omitempty"`
}

func (r umamiStandbyNameRelease) executor() umamiReplacementOwner {
	if r.Executor != nil {
		return *r.Executor
	}
	return r.Owner
}

type umamiStandbyNameRecovery struct {
	original          umamiStandbyResume
	eviction          umamiReplacementOwner
	joinUID, previous string
}

func authorizeUmamiStandbyNameRecovery(getenv func(string) string) (umamiStandbyNameRecovery, error) {
	return authorizeCNPGStandbyNameRecovery(getenv, recoverUmamiStandbyNameOperation, "umami-db")
}

func authorizeCNPGStandbyNameRecovery(getenv func(string) string, operation, database string) (umamiStandbyNameRecovery, error) {
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	parts := strings.Split(confirmation, ":")
	refused := errors.New("name recovery requires the exact database journal, terminal eviction and completed join job")
	if (len(parts) != 8 && len(parts) != 9) || parts[0] != operation ||
		getenv("LONGHORN_V2_OPERATION") != operation ||
		getenv("LONGHORN_V2_DATABASE") != database || getenv("LONGHORN_V2_NODE") != "" ||
		!validBenchmarkOwner(parts[2], parts[3]) || !isolationUID.MatchString(parts[4]) ||
		!validBenchmarkOwner(parts[5], parts[6]) || !isolationUID.MatchString(parts[7]) {
		return umamiStandbyNameRecovery{}, refused
	}
	if _, err := cnpgInstanceID(parts[1], database); err != nil {
		return umamiStandbyNameRecovery{}, refused
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return umamiStandbyNameRecovery{}, err
	}
	previous := ""
	if len(parts) == 9 {
		previous = parts[8]
		if !benchmarkRunPattern.MatchString(previous) || previous == getenv("GITHUB_RUN_ID") {
			return umamiStandbyNameRecovery{}, refused
		}
	}
	return umamiStandbyNameRecovery{
		original: umamiStandbyResume{target: parts[1], run: parts[2], source: parts[3], uid: parts[4]},
		eviction: umamiReplacementOwner{Run: parts[5], Source: parts[6]}, joinUID: parts[7], previous: previous,
	}, nil
}

func bindUmamiNameRecovery(cm object, input umamiStandbyNameRecovery, owner umamiReplacementOwner) (umamiStandbyReplacementRecord, error) {
	prior := input.original
	raw := text(cm, "data", "record")
	var record umamiStandbyReplacementRecord
	refused := errors.New("the exact interrupted Umami eviction journal is unverified")
	if len(raw) > 65536 || json.Unmarshal([]byte(raw), &record) != nil ||
		!validUmamiOriginalReplacement(record) || record.Original.Consumer.Name != prior.target ||
		record.Run != prior.run || record.Source != prior.source ||
		!validBenchmarkOwner(owner.Run, owner.Source) || owner.Run == prior.run || owner.Run == input.eviction.Run ||
		(record.Original.Database.Name == "umami-db" && (owner.Source == prior.source || owner.Source == input.eviction.Source)) {
		return record, refused
	}
	eviction := umamiReplacementOwner{Run: record.Run, Source: record.Source}
	if record.Continuation != nil {
		eviction = *record.Continuation
	}
	if eviction != input.eviction {
		return record, refused
	}
	if input.previous == "" {
		if record.Phase != umamiReplacementEvictionPending || record.NameRelease != nil || record.Replacement != nil {
			return record, refused
		}
	} else if !umamiNameReleaseCanResume(record) || record.NameRelease.Join.UID != input.joinUID ||
		record.NameRelease.executor().Run != input.previous || owner.Run == input.previous {
		return record, refused
	}
	return record, nil
}

func umamiNameReleaseCanResume(record umamiStandbyReplacementRecord) bool {
	if record.NameRelease == nil {
		return false
	}
	switch record.Phase {
	case umamiNameFencePending, umamiNameFenced, umamiJoinDeletePending, umamiClaimDeletePending, umamiNameOriginalPreserved, umamiReplacementOriginalDetached:
		return record.Replacement == nil
	case umamiReplacementStandbyRebuilt:
		return record.Replacement != nil && validUmamiReplacementStorage(record, *record.Replacement)
	default:
		return false
	}
}

func validUmamiNameReleaseProgress(previous, next umamiStandbyReplacementRecord) bool {
	release := next.NameRelease
	name := next.Original.Consumer.Name
	umami := next.Original.Database.Name == "umami-db"
	if release == nil || !validBenchmarkOwner(release.Owner.Run, release.Owner.Source) ||
		release.Join.Namespace != next.Original.Consumer.Namespace || !isolationUID.MatchString(release.Join.UID) ||
		release.Join.UID == next.Original.Consumer.UID {
		return false
	}
	eviction := umamiReplacementOwner{Run: next.Run, Source: next.Source}
	if next.Continuation != nil {
		eviction = *next.Continuation
	}
	switch release.Join.Name {
	case name + "-join":
		if release.Owner.Run == next.Run || release.Owner.Run == eviction.Run ||
			umami && (release.Owner.Source == next.Source || release.Owner.Source == eviction.Source) {
			return false
		}
	case name:
		// The run that evicted the member can watch the operator reuse its name, and
		// release that name itself.
		if release.Owner != eviction && (release.Owner.Run == next.Run || release.Owner.Run == eviction.Run) {
			return false
		}
	default:
		return false
	}
	if previous.Phase == umamiReplacementEvictionPending {
		return next.Phase == umamiNameFencePending && previous.NameRelease == nil && release.Executor == nil && release.Fence == (benchmarkFenceReceipt{})
	}
	before := previous.NameRelease
	if before == nil || before.Owner != release.Owner || before.Join != release.Join {
		return false
	}
	if next.Phase == previous.Phase {
		if previous.Phase == umamiNameFencePending && before.Fence == (benchmarkFenceReceipt{}) &&
			isolationUID.MatchString(release.Fence.PolicyUID) && release.Fence.BindingUID == "" &&
			reflect.DeepEqual(before.Executor, release.Executor) {
			return true
		}
		executor := release.executor()
		return umamiNameReleaseCanResume(previous) && release.Executor != nil &&
			validBenchmarkOwner(executor.Run, executor.Source) && executor.Run != before.executor().Run &&
			executor.Run != before.Owner.Run && executor.Run != previous.Run &&
			(previous.Continuation == nil || executor.Run != previous.Continuation.Run) &&
			before.Fence == release.Fence
	}
	if !reflect.DeepEqual(before.Executor, release.Executor) {
		return false
	}
	switch previous.Phase {
	case umamiNameFencePending:
		return next.Phase == umamiNameFenced && isolationUID.MatchString(release.Fence.PolicyUID) &&
			before.Fence.PolicyUID == release.Fence.PolicyUID && before.Fence.BindingUID == "" &&
			isolationUID.MatchString(release.Fence.BindingUID) && release.Fence.PolicyUID != release.Fence.BindingUID
	case umamiNameFenced:
		return next.Phase == umamiJoinDeletePending && before.Fence == release.Fence
	case umamiJoinDeletePending:
		return next.Phase == umamiClaimDeletePending && before.Fence == release.Fence
	case umamiClaimDeletePending:
		return next.Phase == umamiNameOriginalPreserved && before.Fence == release.Fence
	case umamiNameOriginalPreserved:
		return next.Phase == umamiReplacementOriginalDetached && before.Fence == release.Fence
	default:
		return false
	}
}

func runUmamiNameRecovery(ctx context.Context, c client, input umamiStandbyNameRecovery, owner umamiReplacementOwner) error {
	if c.context != "admin@prod" {
		return errors.New("the Umami name recovery requires the protected production workflow")
	}
	cm, err := c.get(ctx, "configmap", umamiStandbyJournalNamespace, "longhorn-v2-standby-replacement-"+input.original.target, false)
	if err != nil {
		return err
	}
	record, err := bindUmamiNameRecovery(cm, input, owner)
	if err != nil {
		return err
	}
	journal := umamiStandbyReplacementJournal{c: c, uid: input.original.uid, record: record, resume: &owner}
	if _, err = journal.read(ctx); err != nil {
		return err
	}
	for _, prior := range []umamiReplacementOwner{{Run: input.original.run, Source: input.original.source}, input.eviction} {
		run, readErr := readFinishedMigrationRun(ctx, c, prior.Run, prior.Source)
		if readErr != nil || !run.interruptedFirstAttempt() {
			return errors.New("previous Umami eviction workflow is not a verified terminal attempt")
		}
	}
	if record.Phase != umamiNameOriginalPreserved && record.Phase != umamiReplacementOriginalDetached &&
		record.Phase != umamiReplacementStandbyRebuilt {
		if err = verifyUmamiNameReleaseArchive(ctx, &journal); err != nil {
			return err
		}
	}
	if record.NameRelease != nil {
		prior := record.NameRelease.executor()
		run, readErr := readFinishedMigrationRun(ctx, c, prior.Run, prior.Source)
		if readErr != nil || run.Attempt != 1 ||
			(run.Conclusion == "success" && record.Phase != umamiReplacementStandbyRebuilt) {
			return errors.New("the interrupted name recovery is not a verified terminal attempt")
		}
		if record.Phase == umamiReplacementStandbyRebuilt {
			return verifyCompletedUmamiNameRecovery(ctx, &journal)
		}
		next := journal.record
		release := *next.NameRelease
		release.Executor = &owner
		next.NameRelease = &release
		if err = journal.transition(ctx, next); err != nil {
			return err
		}
		return finishUmamiNameRecovery(ctx, &journal)
	}
	original := journal.record.Original
	join := benchmarkResource{Name: original.Consumer.Name + "-join", Namespace: original.Consumer.Namespace, UID: input.joinUID}
	member, err := c.get(ctx, "pod", original.Consumer.Namespace, original.Consumer.Name, true)
	if err != nil {
		return err
	}
	if member != nil && text(member, "metadata", "uid") == input.joinUID {
		join = benchmarkIdentity(member)
	}
	return startUmamiNameRecovery(ctx, &journal, join)
}

func startUmamiNameRecovery(ctx context.Context, j *umamiStandbyReplacementJournal, join benchmarkResource) error {
	if _, _, err := readUmamiNameReleaseState(ctx, j, join, true); err != nil {
		return err
	}
	next := j.record
	next.Phase = umamiNameFencePending
	next.NameRelease = &umamiStandbyNameRelease{Owner: j.executor(), Join: join}
	if err := j.transition(ctx, next); err != nil {
		return err
	}
	return finishUmamiNameRecovery(ctx, j)
}

func verifyCompletedUmamiNameRecovery(ctx context.Context, j *umamiStandbyReplacementJournal) error {
	if j.record.Phase != umamiReplacementStandbyRebuilt || !umamiNameReleaseCanResume(j.record) {
		return errors.New("the Umami name recovery has no recorded completed replacement")
	}
	if err := observeUmamiReleasedOriginal(ctx, j, false); err != nil {
		return err
	}
	replacement, err := readUmamiReplacementStorage(ctx, j)
	if err != nil || !recoveryJSONEqual(replacement, *j.record.Replacement) {
		return errors.New("the completed Umami replacement differs from the original V2 receipt")
	}
	_, err = j.read(ctx)
	return err
}

func advanceUmamiNameRelease(ctx context.Context, j *umamiStandbyReplacementJournal, phase string) error {
	next := j.record
	next.Phase = phase
	return j.transition(ctx, next)
}

func finishUmamiNameRecovery(ctx context.Context, j *umamiStandbyReplacementJournal) error {
	release := j.record.NameRelease
	if release == nil || release.executor() != j.executor() {
		return errors.New("the Umami claim name release has no verified workflow owner")
	}
	if j.record.Phase == umamiNameFencePending {
		if _, _, err := readUmamiNameReleaseState(ctx, j, release.Join, true); err != nil {
			return err
		}
		if err := installUmamiNameFence(ctx, j); err != nil {
			return err
		}
	}
	if j.record.Phase == umamiNameFenced {
		if err := advanceUmamiNameRelease(ctx, j, umamiJoinDeletePending); err != nil {
			return err
		}
	}
	if j.record.Phase == umamiJoinDeletePending {
		if err := releaseUmamiStaleJoin(ctx, j); err != nil {
			return err
		}
		if err := advanceUmamiNameRelease(ctx, j, umamiClaimDeletePending); err != nil {
			return err
		}
	}
	if j.record.Phase == umamiClaimDeletePending {
		if err := releaseUmamiOriginalClaimName(ctx, j); err != nil {
			return err
		}
		if err := advanceUmamiNameRelease(ctx, j, umamiNameOriginalPreserved); err != nil {
			return err
		}
	}
	if j.record.Phase == umamiNameOriginalPreserved {
		if err := removeUmamiNameFence(ctx, j); err != nil {
			return err
		}
		if err := advanceUmamiNameRelease(ctx, j, umamiReplacementOriginalDetached); err != nil {
			return err
		}
	}
	return observeUmamiReplacementReady(ctx, j)
}

func releaseUmamiStaleJoin(ctx context.Context, j *umamiStandbyReplacementJournal) error {
	c, original, release := j.c, j.record.Original, j.record.NameRelease
	if err := proveUmamiNameFence(ctx, j); err != nil {
		return err
	}
	if cnpgReusedMember(original, release.Join) {
		return releaseCNPGReusedMember(ctx, j)
	}
	job, err := c.get(ctx, "jobs.batch", release.Join.Namespace, release.Join.Name, true)
	if err != nil {
		return err
	}
	if job != nil {
		if benchmarkIdentity(job) != release.Join {
			return errors.New("the witnessed Umami join job was replaced")
		}
		if value(job, "metadata", "deletionTimestamp") == nil {
			observed, _, readErr := readUmamiNameReleaseState(ctx, j, release.Join, true)
			if readErr != nil {
				return readErr
			}
			path := "/apis/batch/v1/namespaces/" + original.Consumer.Namespace + "/jobs/" + release.Join.Name
			if err = c.deleteObserved(ctx, j.executor().Source, path, observed); err != nil {
				return err
			}
		}
	}
	return waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		_, _, readErr := readUmamiNameReleaseState(ctx, j, release.Join, false)
		return readErr
	})
}

func releaseUmamiOriginalClaimName(ctx context.Context, j *umamiStandbyReplacementJournal) error {
	c, original, release := j.c, j.record.Original, j.record.NameRelease
	// The operator can still count a member that was removed a moment ago. One complete
	// check of the archive, the restore proof and all storage takes several minutes.
	var lastProof error
	if err := waitReadyWithin(ctx, 12*time.Minute, func(ctx context.Context) error {
		proof := verifyUmamiNameReleaseArchive(ctx, j)
		if ctx.Err() == nil {
			lastProof = proof
		}
		return proof
	}); err != nil {
		return errors.Join(err, lastProof)
	}
	if err := proveUmamiNameFence(ctx, j); err != nil {
		return err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", original.Claim.Namespace, original.Claim.Name, true)
	if err != nil {
		return err
	}
	if claim != nil {
		if benchmarkIdentity(claim) != original.Claim {
			return errors.New("the witnessed Umami claim was replaced before releasing its name")
		}
		if value(claim, "metadata", "deletionTimestamp") == nil {
			_, observed, readErr := readUmamiNameReleaseState(ctx, j, release.Join, false)
			if readErr != nil {
				return readErr
			}
			path := "/api/v1/namespaces/" + original.Claim.Namespace + "/persistentvolumeclaims/" + original.Claim.Name
			if err = c.deleteObserved(ctx, j.executor().Source, path, observed); err != nil {
				return err
			}
		}
	}
	return waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return observeUmamiReleasedOriginal(ctx, j, true)
	})
}
