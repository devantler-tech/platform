package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/devantler-tech/kturbine/notes"
)

type roleSnapshot struct {
	baseline string
	working  string
	digest   [sha256.Size]byte
}

type snapshotHarness func(context.Context, []string, io.Reader, io.Writer, io.Writer, string, *runRecord) ([]byte, bool, error)

const stagedSnapshotObject = stateFolder + "next-state.tar"

var errPrivateRetention = notes.ErrPrivateRetention

func (s *stateStore) runWithSnapshot(ctx, processCtx context.Context, harness snapshotHarness, args []string, stdin io.Reader, stdout, stderr io.Writer, record *runRecord, signIn *signInSession, retain func(string) error) (_ []byte, err error) {
	store, err := notes.New(s.url.String())
	if err != nil {
		return nil, fmt.Errorf("open private snapshot store: %w", err)
	}
	scratch, err := os.MkdirTemp("", "lane-memory.")
	if err != nil {
		return nil, err
	}
	defer func() {
		if !errors.Is(err, errPrivateRetention) {
			err = errors.Join(err, os.RemoveAll(scratch))
		}
	}()
	snapshot, err := store.BeginSnapshot(processCtx, scratch, stderr)
	if err != nil {
		return nil, fmt.Errorf("restore private snapshot: %w", err)
	}
	workspace := snapshot.Workspace()
	restoredPrivate := privateLines(workspace)
	record.started = time.Now().UTC()
	terminal, success, processErr := harness(processCtx, args, stdin, stdout, stderr, workspace, record)
	record.ended = time.Now().UTC()
	record.turnFailed = !success
	record.private = append(restoredPrivate, privateLines(workspace)...)
	record.secrets = append(signIn.secrets(), os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"))
	if !success {
		return terminal, errors.Join(processErr, signIn.close(ctx))
	}
	if processErr != nil {
		return nil, processErr
	}
	if err := snapshot.Save(processCtx, stderr, retain); err != nil {
		return nil, err
	}
	if err := signIn.close(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return terminal, nil
}

func releaseArchiveLease(ctx context.Context, lease *stateLease) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return lease.unlock(cleanup)
}

func (s *stateStore) beginSnapshot(ctx context.Context, scratch string, notice io.Writer) (_ roleSnapshot, err error) {
	snapshot := roleSnapshot{
		baseline: filepath.Join(scratch, "baseline"),
		working:  filepath.Join(scratch, "memory"),
	}
	for _, directory := range []string{snapshot.baseline, snapshot.working} {
		if err := os.Mkdir(directory, 0700); err != nil {
			return roleSnapshot{}, err
		}
	}
	if err := s.restoreSnapshot(ctx, snapshot.baseline, notice); err != nil {
		return roleSnapshot{}, err
	}
	archive := filepath.Join(scratch, "baseline.tar")
	snapshot.digest, err = writeArchive(snapshot.baseline, archive)
	if err != nil {
		return roleSnapshot{}, err
	}
	file, err := os.Open(archive)
	if err != nil {
		return roleSnapshot{}, err
	}
	return snapshot, errors.Join(restoreArchive(snapshot.working, file), file.Close())
}

func (s *stateStore) restoreSnapshot(ctx context.Context, target string, notice io.Writer) (err error) {
	lease, err := s.acquire(ctx, notice)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, releaseArchiveLease(ctx, lease)) }()
	return s.restore(ctx, target)
}

// finishSnapshot is called only after a successful turn. The recovery sink
// retains the reconciled archive when available, or this turn's own archive
// if the commit failed before reconciliation completed.
func (s *stateStore) finishSnapshot(ctx context.Context, turn roleSnapshot, notice io.Writer, retain func(string) error) error {
	if retain == nil {
		return errors.New("private archive recovery is required")
	}
	scratch := filepath.Dir(turn.working)
	candidate := filepath.Join(scratch, "candidate.tar")
	updated, err := writeArchive(turn.working, candidate)
	if err != nil || updated == turn.digest {
		return err
	}
	recoveryArchive, err := s.commitSnapshot(ctx, turn, scratch, notice)
	if err == nil {
		return nil
	}
	if recoveryArchive == "" {
		recoveryArchive = candidate
	}
	if retainErr := retain(recoveryArchive); retainErr != nil {
		return errors.Join(err, errPrivateRetention, retainErr)
	}
	return err
}

func (s *stateStore) commitSnapshot(ctx context.Context, turn roleSnapshot, scratch string, notice io.Writer) (_ string, err error) {
	latest := filepath.Join(scratch, "latest")
	if err := os.Mkdir(latest, 0700); err != nil {
		return "", err
	}
	lease, err := s.acquire(ctx, notice)
	if err != nil {
		return "", err
	}
	release := true
	defer func() {
		if release {
			err = errors.Join(err, releaseArchiveLease(ctx, lease))
		}
	}()
	if err := s.restore(ctx, latest); err != nil {
		return "", err
	}
	archive := filepath.Join(scratch, "commit.tar")
	if err := writeReconciledArchive(turn.baseline, turn.working, latest, archive); err != nil {
		return "", fmt.Errorf("reconcile private archive: %w", err)
	}
	// Withhold UNLOCK if either the indefinite fence or the canonical save
	// has an uncertain outcome.
	release = false
	if _, err := lease.refresh(ctx, "Infinite"); err != nil {
		return archive, fmt.Errorf("fence state save: %w", err)
	}
	release = true
	if err := lease.stageSnapshot(ctx, archive); err != nil {
		return archive, fmt.Errorf("stage reconciled archive: %w", err)
	}
	release = false
	if err := lease.save(ctx, archive); err != nil {
		return archive, fmt.Errorf("save state: %w", err)
	}
	release = true
	return archive, nil
}

// Keep one complete copy on the role store before replacing its canonical
// archive. Recovery still has that copy if the worker exits during the PUT.
func (l *stateLease) stageSnapshot(ctx context.Context, archive string) (err error) {
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, io.NewSectionReader(file, 0, info.Size())); err != nil {
		return err
	}
	staging := *l.store
	staging.object = stagedSnapshotObject
	stageLease := *l
	stageLease.store = &staging
	if err := stageLease.put(ctx, io.NewSectionReader(file, 0, info.Size()), "application/x-tar"); err != nil {
		return err
	}
	digest, err := staging.candidateDigest(ctx)
	if err != nil {
		return fmt.Errorf("read staged archive: %w", err)
	}
	if digest != fmt.Sprintf("%x", hash.Sum(nil)) {
		return errors.New("staged archive readback did not match the reconciled archive")
	}
	return nil
}
