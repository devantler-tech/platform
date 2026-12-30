package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// dataFolder is where a run works. Its files lie on the disk of the server the run is on,
// and when the turn ends the agent service writes a copy of them to the same disk before
// it uploads it. A long run's clones and build caches have filled a server that way, and
// other services were evicted from it (devantler-tech/platform#8966).
var dataFolder = "/data"

// clearTime is how long the end of a run waits for the clean-up.
var clearTime = 3 * time.Minute

// A later turn of the same session needs these: the checkout, and what kagent and the
// harnesses keep there.
var keptFolders = map[string]bool{"workspace": true, "kagent": true, "claude": true, "codex": true}

// These go at the end of every run, also when an interrupted one left them. Tools put the
// caches in the home directory, which is dataFolder; scratchFolder makes the last one.
// Other hidden folders hold settings, so they stay.
var cacheFolders = map[string]bool{".cache": true, ".npm": true, "work": true}

// scratchFolder makes a folder for the turn's temporary files on that disk, and returns the
// variable that points tools to it. The sandbox keeps /tmp in the run's memory, so a clone
// or a Go build there counts towards the run's limit, and a run that passes it is ended at
// once (devantler-tech/platform#8900). clearLeftovers removes the folder with the others.
func scratchFolder() []string {
	if _, err := os.Stat(dataFolder); err != nil {
		return nil
	}
	folder := filepath.Join(dataFolder, "work", "tmp")
	if err := os.MkdirAll(folder, 0700); err != nil {
		return nil // The turn can work without it.
	}
	return []string{"TMPDIR=" + folder}
}

// folderNames is what dataFolder holds before a turn. It is nil where there is none.
func folderNames() map[string]bool {
	entries, err := os.ReadDir(dataFolder)
	if err != nil {
		return nil
	}
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		names[entry.Name()] = true
	}
	return names
}

// clearLeftovers removes the caches, and the folders the turn added beside its checkout.
// The turn is over and saved by then, so it never fails the run.
func clearLeftovers(before map[string]bool, notice io.Writer) {
	if before == nil {
		return
	}
	folder := dataFolder // The removal may outlast this function.
	entries, err := os.ReadDir(folder)
	if err != nil {
		_, _ = fmt.Fprintf(notice, "lane-state: the run's leftovers could not be read: %v\n", err)
		return
	}
	cleared := make(chan error, 1)
	go func() {
		var first error
		for _, entry := range entries {
			name := entry.Name()
			added := !before[name] && !keptFolders[name] && !strings.HasPrefix(name, ".")
			if !entry.IsDir() || !added && !cacheFolders[name] {
				continue
			}
			if err := removeFolder(filepath.Join(folder, name)); err != nil && first == nil {
				first = err
			}
		}
		cleared <- first
	}()
	select {
	case err = <-cleared:
	case <-time.After(clearTime):
		err = fmt.Errorf("not done after %s", clearTime)
	}
	if err != nil {
		_, _ = fmt.Fprintf(notice, "lane-state: some of the run's leftovers stay: %v\n", err)
	}
}

// removeFolder also removes folders without write permission, which Go's module cache has.
func removeFolder(folder string) error {
	if os.RemoveAll(folder) == nil {
		return nil
	}
	_ = filepath.WalkDir(folder, func(path string, entry fs.DirEntry, _ error) error {
		if entry != nil && entry.IsDir() {
			_ = os.Chmod(path, 0700) // #nosec G302 -- a folder needs the x bit
		}
		return nil
	})
	return os.RemoveAll(folder)
}

// fileUse is how full the file system under dataFolder is. Counting the run's own files
// would mean a walk through every clone and package at each look.
type fileUse struct {
	at   time.Time
	used uint64 // bytes
}

// readFiles is nil where the folder does not exist or its file system does not tell.
func readFiles() *fileUse {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dataFolder, &stat); err != nil || stat.Bfree > stat.Blocks {
		return nil
	}
	return &fileUse{at: time.Now().UTC(), used: (stat.Blocks - stat.Bfree) * uint64(stat.Bsize)} // #nosec G115 -- a block size is positive
}

func (f *fileUse) fact() string {
	return fmt.Sprintf("Most disk: %.1f GB in use on the file system of %s at %s", float64(f.used)/1e9, dataFolder, f.at.Format("15:04:05Z"))
}

// mostUse is what a run used at its largest looks.
type mostUse struct {
	memory *memoryUse
	files  *fileUse
}

func (m *mostUse) lookAtFiles() {
	if use := readFiles(); use != nil && (m.files == nil || use.used > m.files.used) {
		m.files = use
	}
}

// lookAtMemory notices a peak between two reports. A test or a build can need several times
// what the run needs before and after it. The programs are only counted at a new peak.
func (m *mostUse) lookAtMemory() {
	if m.memory != nil && memoryInUse() <= m.memory.used {
		return
	}
	if use := readMemory(); use != nil && (m.memory == nil || use.used > m.memory.used) {
		m.memory = use
	}
}

// look takes a new look, and returns what an unfinished run's report says about it.
func (m *mostUse) look() (facts []string) {
	if use := readMemory(); use != nil {
		if m.memory == nil || use.used > m.memory.used {
			m.memory = use
		}
		facts = append(facts, use.fact("Memory now"))
	}
	m.lookAtFiles()
	return append(facts, m.facts()...)
}

func (m *mostUse) facts() (facts []string) {
	if m.memory != nil {
		facts = append(facts, m.memory.fact("Most memory"))
	}
	if m.files != nil {
		facts = append(facts, m.files.fact())
	}
	return facts
}
