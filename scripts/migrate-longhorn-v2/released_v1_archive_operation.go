package main

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"time"
)

const (
	releasedV1ArchiveOperation         = "archive-released-wedding-v1"
	releasedV1DatabaseArchiveOperation = "archive-released-database-v1"
)

var releasedV1ArchiveConfirm = regexp.MustCompile(`^(pvc-[a-f0-9-]{36}):([a-f0-9]{64}):(prod-worker-[123])$`)

type releasedV1ArchiveInput struct {
	PV, Digest, Node string
	Database         bool
}

func (input releasedV1ArchiveInput) journalName() string {
	prefix := "wedding-v1-archive-"
	if input.Database {
		prefix = "database-v1-archive-"
	}
	return prefix + strings.TrimPrefix(input.PV, "pvc-")
}

func authorizeReleasedV1Archive(getenv func(string) string) (releasedV1ArchiveInput, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	operation := getenv("LONGHORN_V2_OPERATION")
	confirmation, matches := strings.CutPrefix(raw, operation+":")
	fields := releasedV1ArchiveConfirm.FindStringSubmatch(confirmation)
	if !matches || len(fields) != 4 || !isolationUID.MatchString(fields[1][len("pvc-"):]) ||
		(operation != releasedV1ArchiveOperation && operation != releasedV1DatabaseArchiveOperation) ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return releasedV1ArchiveInput{}, errReleasedV1Archive
	}
	return releasedV1ArchiveInput{PV: fields[1], Digest: fields[2], Node: fields[3],
		Database: operation == releasedV1DatabaseArchiveOperation}, authorizeWorkflow(getenv, raw)
}

func runReleasedV1Archive(ctx context.Context, c client, run, source string, input releasedV1ArchiveInput) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) ||
		!releasedV1ArchiveConfirm.MatchString(input.PV+":"+input.Digest+":"+input.Node) ||
		!isolationUID.MatchString(input.PV[len("pvc-"):]) {
		return errReleasedV1Archive
	}
	ctx, cancel := context.WithTimeout(ctx, 32*time.Minute)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	name := input.journalName()
	cm, err := c.get(ctx, "configmap", "longhorn-system", name, true)
	if err != nil {
		return err
	}
	if cm == nil {
		if err := c.createReleasedV1ArchiveRecord(ctx, run, source, input); err != nil {
			return err
		}
	} else if err := c.adoptReleasedV1ArchiveAttempt(ctx, cm, run, source, input); err != nil {
		return err
	}
	for range releasedV1ArchivePhases {
		current, err := c.get(ctx, "configmap", "longhorn-system", name, false)
		if err != nil {
			return err
		}
		r, err := readReleasedV1ArchiveRecord(current)
		if err != nil || r.AttemptRun != run || r.AttemptSource != source || !r.matchesInput(input) {
			return errors.Join(err, errReleasedV1Archive)
		}
		if r.Phase == "complete" {
			return c.proveCompletedReleasedV1Archive(ctx, r)
		}
		if err := c.continueReleasedV1Archive(ctx, current, r); err != nil {
			return err
		}
	}
	return errReleasedV1Archive
}

func (r releasedV1ArchiveRecord) matchesInput(input releasedV1ArchiveInput) bool {
	return r.SourceVolume.PVName == input.PV && r.Confirmation == input.Digest && r.Node == input.Node &&
		((input.Database && r.SourceVolume.databaseSource()) || (!input.Database && r.SourceVolume.weddingSource()))
}

func (c client) createReleasedV1ArchiveRecord(ctx context.Context, run, source string, input releasedV1ArchiveInput) error {
	original, _, err := c.readReleasedV1ArchiveSource(ctx, input.PV, input.Digest)
	if err != nil || (input.Database && !original.databaseSource()) || (!input.Database && !original.weddingSource()) {
		return errors.Join(err, errReleasedV1Archive)
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return err
	}
	if err := verifyKeeperCopyHostname(ctx, c, input.Node); err != nil {
		return err
	}
	r := releasedV1ArchiveRecord{
		Run: run, Source: source, AttemptRun: run, AttemptSource: source, Node: input.Node,
		Confirmation: input.Digest, SourceVolume: original, Phase: "namespace-requested",
	}
	desired, err := r.configMap()
	if err != nil {
		return err
	}
	_, writeErr := c.create(ctx, source, desired)
	if readErr := c.currentReleasedV1Archive(ctx, r); readErr != nil {
		return errors.Join(writeErr, readErr)
	}
	return nil
}

func (c client) adoptReleasedV1ArchiveAttempt(ctx context.Context, cm object, run, source string, input releasedV1ArchiveInput) error {
	r, err := readReleasedV1ArchiveRecord(cm)
	if err != nil || !r.matchesInput(input) || r.AttemptRun == run {
		return errors.Join(err, errReleasedV1Archive)
	}
	prior, err := previousMigrationRun(ctx, c, r.AttemptRun, r.AttemptSource)
	if err != nil {
		return err
	}
	switch text(prior, "conclusion") {
	case "failure", "cancelled", "timed_out":
	case "success":
		if r.Phase != "complete" {
			return errReleasedV1Archive
		}
	default:
		return errReleasedV1Archive
	}
	r.AttemptRun, r.AttemptSource = run, source
	return c.replaceReleasedV1ArchiveRecord(ctx, cm, r)
}

func (c client) continueReleasedV1Archive(ctx context.Context, cm object, r releasedV1ArchiveRecord) error {
	switch r.Phase {
	case "namespace-requested":
		return c.createReleasedV1ArchiveNamespace(ctx, cm, r)
	case "destination-requested":
		return c.stageReleasedV1Archive(ctx, cm, r)
	case "destination-verified":
		return c.prepareReleasedV1ArchiveOriginal(ctx, cm, r)
	case "source-bind-requested":
		if err := c.bindReleasedV1ArchiveSource(ctx, r); err != nil {
			return err
		}
		r.Phase = "copy-isolation-requested"
		return c.advanceReleasedV1Archive(ctx, cm, r)
	case "copy-isolation-requested":
		return c.prepareReleasedV1ArchiveCopy(ctx, cm, r)
	case "copy-release-requested":
		if restarted, err := c.restartReleasedV1ArchiveCopy(ctx, cm, r); err != nil || restarted {
			return err
		}
		return c.recordReleasedV1ArchiveIsolation(ctx, cm, r)
	case "copy-isolation-verified":
		if restarted, err := c.restartReleasedV1ArchiveCopy(ctx, cm, r); err != nil || restarted {
			return err
		}
		return c.executeReleasedV1ArchiveCopy(ctx, cm, r)
	case "archive-copied":
		return c.finishReleasedV1ArchiveSource(ctx, cm, r)
	case "original-restored":
		return c.finishReleasedV1Archive(ctx, cm, r)
	default:
		return errReleasedV1Archive
	}
}

func (c client) createReleasedV1ArchiveNamespace(ctx context.Context, cm object, r releasedV1ArchiveRecord) error {
	if err := c.currentReleasedV1Archive(ctx, r); err != nil {
		return err
	}
	a, err := r.assets()
	if err != nil {
		return err
	}
	namespace, err := c.get(ctx, "namespace", "", a.scope(), true)
	if err != nil {
		return err
	}
	var writeErr error
	if namespace == nil {
		_, writeErr = c.create(ctx, r.AttemptSource, a.namespace())
		namespace, err = c.get(ctx, "namespace", "", a.scope(), false)
	}
	if err != nil || !recoveredNativeObject(namespace, "v1", "Namespace", "") ||
		text(namespace, "metadata", "annotations", releasedV1ArchiveOwner) != a.owner() {
		return errors.Join(err, writeErr, errReleasedV1Archive)
	}
	next := r
	next.Phase, next.Namespace = "destination-requested", benchmarkIdentity(namespace)
	if err := waitReadyWithin(ctx, 30*time.Second, func(ctx context.Context) error {
		return c.verifyReleasedArchiveNamespace(ctx, a, next.Namespace)
	}); err != nil {
		return err
	}
	return c.advanceReleasedV1Archive(ctx, cm, next)
}

func (c client) proveCompletedReleasedV1Archive(ctx context.Context, r releasedV1ArchiveRecord) error {
	if err := c.currentReleasedV1Archive(ctx, r); err != nil {
		return err
	}
	if err := c.verifyReleasedV1ArchiveDetached(ctx, r); err != nil {
		return err
	}
	original, _, err := c.readReleasedV1ArchiveSource(ctx, r.SourceVolume.PVName, r.Confirmation)
	if err != nil || !reflect.DeepEqual(original, r.SourceVolume) {
		return errors.Join(err, errReleasedV1Archive)
	}
	return nil
}
