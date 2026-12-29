package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A run can die without a signal: its sandbox is killed at its memory limit, or its
// server is lost (devantler-tech/platform#8900). So while it works, the harness keeps
// a copy of the role's memory in the store, and a report that says how far it came.
//
// The copy is an object of its own, so a run under way never touches the last good
// memory. It names the memory it began with, and the next run takes it only while the
// store still holds that one. A run that ends well saves newer memory, which makes the
// copy void.
const checkpointObject = stateFolder + "checkpoint.tar"

// A copy is taken only when the memory did not change since the last look, so it is
// not taken in the middle of an edit. That makes it at most two looks old, unless the
// run keeps writing.
var checkpointEvery = 10 * time.Minute

// A run that passes its memory limit is ended at once, so its reports must know the peaks
// between two looks too.
var memoryEvery = 15 * time.Second

// A larger copy is neither saved nor read.
var checkpointLimit int64 = 256 << 20

const (
	checkpointTime = time.Minute
	// voidCheckpoint replaces a copy that no later run may take.
	voidCheckpoint = "void\n"
	unfinishedRun  = "The run was still going when it saved this report. If no other report replaced it, the run was cut off."
)

// checkpoint is the copy a run keeps in its role's store.
type checkpoint struct {
	lease *stateLease
	base  [sha256.Size]byte // the memory the store holds
	saved bool              // the store may hold a copy that is not void
}

// resume replaces the restored memory in workspace with the copy of a run that did not
// finish, if the store has one for this memory. The copy is an extra: one that cannot be
// read is left out, and the run starts with the last good memory.
func (c *checkpoint) resume(ctx context.Context, workspace string, notice io.Writer) (bool, error) {
	source := *c.lease.store
	source.object = checkpointObject
	data, err := source.read(ctx, checkpointLimit)
	if err != nil {
		_, _ = fmt.Fprintf(notice, "lane-state: a copy of an unfinished run's memory could not be read, so it is left out: %v\n", err)
		c.saved = true // It may be there, and a later run could read it.
		return false, ctx.Err()
	}
	// A copy that is left out here could fit again if the memory ever has the same bytes as
	// before, so the end of this run makes that one void too.
	c.saved = len(data) > 0 && string(data) != voidCheckpoint
	archive, ours := bytes.CutPrefix(data, fmt.Appendf(nil, "%x\n", c.base))
	if !ours {
		return false, nil
	}
	copied := workspace + ".checkpoint"
	if err := os.Mkdir(copied, 0700); err != nil {
		return false, err
	}
	if err := restoreArchive(copied, bytes.NewReader(archive)); err != nil {
		// The run died while it saved the copy. The last good memory is still there.
		_, _ = fmt.Fprintf(notice, "lane-state: the unfinished run's memory is not whole, so it is left out: %v\n", err)
		return false, os.RemoveAll(copied)
	}
	if err := errors.Join(os.RemoveAll(workspace), os.Rename(copied, workspace)); err != nil {
		return false, err
	}
	return true, nil
}

// keep saves the copy and the report until ctx ends. It never fails the run. It returns
// what the run used at its largest looks.
func (c *checkpoint) keep(ctx context.Context, workspace string, current [sha256.Size]byte, record runRecord, notice io.Writer) (most mostUse) {
	archive := filepath.Join(filepath.Dir(workspace), "checkpoint.tar")
	header := fmt.Appendf(nil, "%x\n", c.base)
	seen, kept := current, current
	look := time.NewTicker(checkpointEvery)
	defer look.Stop()
	peak := time.NewTicker(memoryEvery)
	defer peak.Stop()
	for {
		select {
		case <-ctx.Done():
			return most
		case <-peak.C:
			most.lookAtMemory()
			continue
		case <-look.C:
		}
		digest, err := writeArchiveWithPrefix(workspace, archive, header)
		if err == nil && digest == seen && digest != kept {
			if err = c.save(ctx, archive); err == nil {
				kept = digest
			}
		}
		seen = digest
		now := record
		now.Facts = append(slices.Clone(record.Facts), most.look()...)
		err = errors.Join(err, os.RemoveAll(archive), c.lease.store.saveUnfinished(ctx, now))
		if err != nil && ctx.Err() == nil {
			_, _ = fmt.Fprintf(notice, "lane-state: the run goes on, but its state so far was not saved: %v\n", err)
		}
	}
}

func (c *checkpoint) save(ctx context.Context, archive string) (err error) {
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() > checkpointLimit {
		return fmt.Errorf("the memory is larger than the %d bytes a copy may have", checkpointLimit)
	}
	// The store may hold the copy even when the answer is lost.
	c.saved = true
	return c.put(ctx, io.NewSectionReader(file, 0, info.Size()))
}

// void makes sure no later run takes the copy of a run that ended well.
func (c *checkpoint) void(ctx context.Context) error {
	if !c.saved {
		return nil
	}
	var err error
	for range 3 {
		void := strings.NewReader(voidCheckpoint)
		if err = c.put(ctx, io.NewSectionReader(void, 0, void.Size())); err == nil || ctx.Err() != nil {
			break
		}
	}
	return err
}

func (c *checkpoint) put(ctx context.Context, body *io.SectionReader) error {
	ctx, cancel := context.WithTimeout(ctx, checkpointTime)
	defer cancel()
	target := *c.lease.store
	target.object = checkpointObject
	lease := *c.lease
	lease.store = &target
	return lease.put(ctx, body, "application/octet-stream")
}

// saveUnfinished saves the report of a run that is still going, which its own report
// replaces when it ends.
func (s *stateStore) saveUnfinished(ctx context.Context, record runRecord) error {
	if !recordRuns {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, checkpointTime)
	defer cancel()
	record.ended, record.outcome = time.Now().UTC(), "unfinished"
	folder := runsFolder + record.started.Format("2006-01-02") + "/"
	for _, collection := range []string{runsFolder, folder} {
		if err := s.makeFolder(ctx, collection); err != nil {
			return err
		}
	}
	return s.put(ctx, folder+"report-"+record.started.Format("150405")+".md",
		strings.NewReader(record.report("", 0, []string{unfinishedRun})), "text/markdown")
}
