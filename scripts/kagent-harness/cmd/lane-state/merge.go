package main

import (
	"archive/tar"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

type stateEntry struct {
	directory bool
	sum       [sha256.Size]byte
}

// writeReconciledArchive creates a candidate beside the live archive. A later
// harness integration must retain the save lease through validation and upload.
func writeReconciledArchive(baseline, proposedDir, latestDir, destination string) (err error) {
	before, err := snapshot(baseline)
	if err != nil {
		return err
	}
	proposed, err := snapshot(proposedDir)
	if err != nil {
		return err
	}
	latest, err := snapshot(latestDir)
	if err != nil {
		return err
	}
	changes, err := reconcileState(before, proposed, latest)
	if err != nil {
		return err
	}
	local := make(map[string]bool, len(changes))
	for _, change := range changes {
		if change.remove {
			delete(latest, change.path)
		} else {
			latest[change.path] = proposed[change.path]
			local[change.path] = true
		}
	}

	proposedRoot, err := os.OpenRoot(proposedDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, proposedRoot.Close()) }()
	latestRoot, err := os.OpenRoot(latestDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, latestRoot.Close()) }()
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	writer := tar.NewWriter(file)
	defer func() {
		err = errors.Join(err, writer.Close(), file.Close())
		if err != nil {
			err = errors.Join(err, os.Remove(destination))
		}
	}()
	names := make([]string, 0, len(latest))
	for name := range latest {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if latest[name].directory {
			if err := writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0700}); err != nil {
				return err
			}
			continue
		}
		root := latestRoot
		if local[name] {
			root = proposedRoot
		}
		if err := writeFile(writer, root, name); err != nil {
			return err
		}
	}
	return nil
}

func snapshot(rootPath string) (map[string]stateEntry, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	entries := make(map[string]stateEntry)
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || name == "." {
			return walkErr
		}
		if err := checkStateEntry(name); err != nil {
			return err
		}
		if entry.IsDir() {
			entries[name] = stateEntry{directory: true}
			return nil
		}
		if !entry.Type().IsRegular() {
			return errors.New("state can contain only regular files and directories")
		}
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		hash := sha256.New()
		if _, err := io.Copy(hash, file); err != nil {
			return errors.Join(err, file.Close())
		}
		if err := file.Close(); err != nil {
			return err
		}
		var sum [sha256.Size]byte
		copy(sum[:], hash.Sum(nil))
		entries[name] = stateEntry{sum: sum}
		return nil
	})
	return entries, errors.Join(err, root.Close())
}

type stateChange struct {
	path   string
	remove bool
}

// reconcileState compares the validated baseline and proposed private workspace
// with the latest archive read under the save lease. It plans changes only.
// The caller must retain the candidate when a conflicting edit needs recovery.
func reconcileState(baseline, proposed, latest map[string]stateEntry) ([]stateChange, error) {
	names := make(map[string]struct{})
	merged := make(map[string]stateEntry, len(latest))
	for name := range baseline {
		names[name] = struct{}{}
	}
	for name := range proposed {
		names[name] = struct{}{}
	}
	for name, entry := range latest {
		merged[name] = entry
	}
	var changes []stateChange
	for name := range names {
		before, wasPresent := baseline[name]
		ours, isPresent := proposed[name]
		theirs, stillPresent := latest[name]
		if ours == before && isPresent == wasPresent || ours == theirs && isPresent == stillPresent {
			continue
		}
		if theirs != before || stillPresent != wasPresent {
			return nil, errors.New("both turns changed the same private state entry")
		}
		if isPresent {
			merged[name] = ours
		} else {
			delete(merged, name)
		}
		changes = append(changes, stateChange{path: name, remove: !isPresent})
	}
	for name := range merged {
		if parent := path.Dir(name); parent != "." && !merged[parent].directory {
			return nil, errors.New("concurrent state changes disagree on a parent directory")
		}
	}
	slices.SortFunc(changes, func(a, b stateChange) int {
		return strings.Compare(a.path, b.path)
	})
	return changes, nil
}
