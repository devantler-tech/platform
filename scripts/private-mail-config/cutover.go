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
		if err := m.disk.replaceMarker(m.target, storeGenerationMarker, storeGenerationUnfinished); err != nil {
			return err
		}
	default:
		return errServedVolume
	}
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
	if err != nil || v.generation != storeGenerationV1 {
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
		return nil
	}
	return disk.replaceMarker(target, servedMarker, storeGenerationV1)
}
