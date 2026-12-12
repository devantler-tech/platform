package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// attemptOption names one activation. A second one needs a new claim, whose name it is,
// so that what undoes the first never undoes the second.
type attemptOption struct{ value string }

var attemptPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// String implements flag.Value.
func (o *attemptOption) String() string { return o.value }

// Set accepts the name of a claim.
func (o *attemptOption) Set(value string) error {
	if !attemptPattern.MatchString(value) {
		return errConfiguration
	}
	o.value = value
	return nil
}

// retiredMark is the old store's marker once a 1.x server may serve its copy. Every setup
// and migration refuses a volume that has it, so the old server cannot start on what is
// behind.
func retiredMark(attempt string) string { return "retired " + attempt + "\n" }

// servedMarker is beside a 1.x store that a server may have accepted mail into. A
// volume that has it is never discarded.
const servedMarker = ".private-mail-served"

// lockVolume keeps migrate, the setup and retire of two Pods from working on one target at
// once: what one of them read stays true until it has written. The lock is the directory
// itself, so it leaves no file, and it ends with the process. It is for one machine.
func lockVolume(dir string) (release func(), err error) {
	directory, err := os.Open(dir) // #nosec G304 -- the mounted volume.
	if err != nil {
		return nil, errConfiguration
	}
	release = func() { _ = directory.Close() }
	if syscall.Flock(int(directory.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		release()
		return nil, errConfiguration
	}
	return release, nil
}

// migrated says that a volume holds a finished copy. A marker alone is not one: the setup
// also writes it on an empty volume, before there is a store. A served copy keeps its mark
// when the migration's record is removed later.
func migrated(dir string) bool {
	generation, err := markerIn(dir, storeGenerationMarker)
	if err != nil || generation != storeGenerationV1 {
		return false
	}
	if !hasStore(dir) {
		return false
	}
	if info, err := os.Lstat(filepath.Join(dir, migrationState)); err == nil && info.IsDir() {
		return true
	}
	served, err := markerIn(dir, servedMarker)
	return err == nil && served == storeGenerationV1
}

// hasStore says that a volume has a store that a server would open. RocksDB 11.8.1 makes a
// new, empty one wherever CURRENT is missing, whatever else a restore that ended early left
// there (DBImpl::Recover, create_if_missing).
func hasStore(dir string) bool {
	path := filepath.Join(dir, "data")
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		return false
	}
	info, err := os.Lstat(filepath.Join(path, "CURRENT"))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

var errServedVolume = errors.New("served volume")

// markerIn reads a marker, or "" if there is none. Anything but a short file is an error.
func markerIn(dir, name string) (string, error) {
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 128 {
		return "", errConfiguration
	}
	content, err := os.ReadFile(path) // #nosec G304 -- a fixed name on a mounted volume.
	return string(content), err
}

// replaceMarker has the whole marker on the disk, or the one before it.
func (d migrationDisk) replaceMarker(dir, name, content string) error {
	next := filepath.Join(dir, name+".new")
	if err := os.Remove(next); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := d.mark(next, content); err != nil {
		return err
	}
	return errors.Join(os.Rename(next, filepath.Join(dir, name)), d.syncEntry(dir))
}

// volumes is what an earlier run left on both volumes.
type volumes struct{ generation, served, retired string }

func readVolumes(source, target string) (v volumes, err error) {
	var errs [3]error
	v.generation, errs[0] = markerIn(target, storeGenerationMarker)
	v.served, errs[1] = markerIn(target, servedMarker)
	v.retired, errs[2] = markerIn(source, storeGenerationMarker)
	return v, errors.Join(errs[:]...)
}

// adopted says that the target holds the finished copy that replaced the source which
// this attempt retired.
func (v volumes) adopted(attempt string) bool {
	return v.generation == storeGenerationV1 && v.retired == retiredMark(attempt) &&
		(v.served == "" || v.served == storeGenerationV1)
}

// discard empties a target that an earlier run left and no server served. The old
// server may have run since, so a finished copy can be behind its source. The marker
// says unfinished until everything else is gone.
func (m migration) discard() error {
	if info, err := os.Lstat(m.target); err != nil || !info.IsDir() {
		return errServedVolume
	}
	if m.unwrittenClaim() {
		m.discarding()
		return errors.Join(os.Remove(filepath.Join(m.target, storeGenerationMarker)), m.disk.syncEntry(m.target))
	}
	v, err := readVolumes(m.source, m.target)
	if err != nil || v.served != "" || v.retired != "" {
		return errServedVolume
	}
	switch v.generation {
	case "":
		return nil
	case storeGenerationUnfinished:
	case storeGenerationV1:
		// A store that the setup made on an empty volume is not a copy of this source.
		if info, err := os.Lstat(filepath.Join(m.target, migrationState)); err != nil || !info.IsDir() {
			return errServedVolume
		}
		m.discarding()
		if err := m.disk.replaceMarker(m.target, storeGenerationMarker, storeGenerationUnfinished); err != nil {
			return err
		}
	default:
		return errServedVolume
	}
	m.discarding()
	entries, err := os.ReadDir(m.target)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if name := entry.Name(); name != "lost+found" && name != storeGenerationMarker {
			if err := os.RemoveAll(filepath.Join(m.target, name)); err != nil {
				return err
			}
		}
	}
	// Everything else is gone on the disk before the marker is.
	if err := m.disk.syncEntry(m.target); err != nil {
		return err
	}
	return errors.Join(os.Remove(filepath.Join(m.target, storeGenerationMarker)), m.disk.syncEntry(m.target))
}

// discarding notes that the target is no longer as it was found.
func (m migration) discarding() {
	if m.discarded != nil {
		*m.discarded = true
	}
}

// unwrittenClaim says that a run ended between making the first marker and writing it
// whole. Nothing was copied then, so the marker is alone on the volume.
func (m migration) unwrittenClaim() bool {
	entries, err := os.ReadDir(m.target)
	if err != nil {
		return false
	}
	alone := false
	for _, entry := range entries {
		switch name := entry.Name(); {
		case name == "lost+found":
		case name == storeGenerationMarker && entry.Type().IsRegular():
			alone = true
		default:
			return false
		}
	}
	info, err := os.Lstat(filepath.Join(m.target, storeGenerationMarker))
	if !alone || err != nil || info.Size() >= int64(len(storeGenerationUnfinished)) {
		return false
	}
	content, err := os.ReadFile(filepath.Join(m.target, storeGenerationMarker))
	retired, markErr := markerIn(m.source, storeGenerationMarker)
	return err == nil && markErr == nil && retired == "" && strings.HasPrefix(storeGenerationUnfinished, string(content))
}

// retireCommand is the last step before a 1.x server may start: from here on the old
// store must not be served. It writes one file beside each store and opens neither.
func retireCommand(args []string, log io.Writer) int {
	f := flag.NewFlagSet("retire", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	source := f.String("source", "", "volume of the stopped 0.16.27 server")
	target := f.String("target", "", "migrated volume")
	var attempt attemptOption
	f.Var(&attempt, "attempt", "the activation that retires it")
	if f.Parse(args) != nil || f.NArg() != 0 || !filepath.IsAbs(*source) || !filepath.IsAbs(*target) || attempt.value == "" {
		_, _ = fmt.Fprintln(log, "Email store retirement refused invalid arguments.")
		return 2
	}
	release, err := lockVolume(*target)
	if err != nil {
		_, _ = fmt.Fprintln(log, "Email store retirement refused; another step holds the volume.")
		return 2
	}
	defer release()
	if retire(realDisk, *source, *target, attempt.value) != nil {
		_, _ = fmt.Fprintln(log, "Email store retirement refused; serving must remain stopped.")
		return 2
	}
	_, _ = fmt.Fprintln(log, "The old Email store is retired; the migrated one may be served.")
	return 0
}

// retire marks the old store first. Until the new one is marked too, no server started.
func retire(disk migrationDisk, source, target, attempt string) error {
	v, err := readVolumes(source, target)
	if err != nil || !migrated(target) {
		return errConfiguration
	}
	if info, err := os.Lstat(filepath.Join(source, "data")); err != nil || !info.IsDir() || !unlocked(source) {
		return errConfiguration
	}
	switch {
	case v.adopted(attempt):
		// An earlier run can have ended before its mark was on the disk.
		if err := disk.syncEntry(source); err != nil {
			return err
		}
	case v.retired == "" && v.served == "":
		if err := disk.replaceMarker(source, storeGenerationMarker, retiredMark(attempt)); err != nil {
			return err
		}
	default:
		return errConfiguration
	}
	if v.served == storeGenerationV1 {
		return disk.syncEntry(target)
	}
	return disk.replaceMarker(target, servedMarker, storeGenerationV1)
}
