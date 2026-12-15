// Command evaluate-wedding-backup-coverage compares the retired shared Wedding
// catalogue with the dedicated backup catalogue.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

const (
	cataloguePrefix   = "cnpg/wedding-db"
	destinationBucket = "wedding-db-backups"
)

var (
	ErrWrongSource       = errors.New("wrong source")
	ErrPartialCopy       = errors.New("partial copy")
	ErrChecksumMismatch  = errors.New("checksum mismatch")
	ErrUnverifiable      = errors.New("unverifiable object")
	ErrIncompleteListing = errors.New("incomplete listing")
	ErrEmptySource       = errors.New("empty source")
	ErrNoBaseBackup      = errors.New("no base backup")
	ErrMalformedListing  = errors.New("malformed listing")
	ErrListingLocation   = errors.New("listing from an unexpected location")
)

// Object is one listed catalogue object, keyed relative to the catalogue prefix.
type Object struct {
	Key          string
	Size         int64
	ETag         string
	SHA256       string
	LastModified time.Time
}

// Listing is a parsed listing and the time its wrapper started it, which is
// zero when the completion record carries no "started" field.
type Listing struct {
	Objects []Object
	Started time.Time
}

var (
	walSegment  = regexp.MustCompile(`^[0-9A-F]{24}$`)
	backupID    = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}$`)
	sha256Hex   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	dataArchive = regexp.MustCompile(`^data\.tar(\.[a-z0-9]+)?$`)
)

// walSegmentOf returns the WAL segment name a catalogue key holds, or "" for any
// other key, such as a timeline history file or a base backup. Barman stores a
// segment under the log directory named by its first 16 characters; a segment
// filename anywhere else is not where recovery looks for it, so it is not a
// segment of this catalogue.
func walSegmentOf(key string) string {
	parts := strings.Split(key, "/")
	if len(parts) != 4 || parts[1] != "wals" {
		return ""
	}
	segment := strings.TrimSuffix(parts[3], ".gz")
	if !walSegment.MatchString(segment) || parts[2] != segment[:16] {
		return ""
	}
	return segment
}

// sameContent compares a content digest when both sides carry one. Otherwise
// it falls back to the ETag, which is a content MD5 only for a single-part
// upload: a multipart ETag depends on how the object was split, so identical
// bytes can differ and different bytes cannot be told apart. That case is
// refused rather than accepted on size alone.
func sameContent(source, copied Object) error {
	if source.SHA256 != "" && copied.SHA256 != "" {
		if source.SHA256 != copied.SHA256 {
			return ErrChecksumMismatch
		}
		return nil
	}
	if isMultipart(source.ETag) || isMultipart(copied.ETag) {
		return ErrUnverifiable
	}
	if source.ETag != copied.ETag {
		return ErrChecksumMismatch
	}
	return nil
}

// isMultipart reports whether an ETag has the "<hash>-<parts>" multipart form.
func isMultipart(etag string) bool {
	return strings.Contains(etag, "-")
}

// index keys objects by name and refuses a listing that names an object twice.
func index(objects []Object) (map[string]Object, error) {
	result := make(map[string]Object, len(objects))
	for _, object := range objects {
		if _, seen := result[object.Key]; seen {
			return nil, fmt.Errorf("%w: duplicate key %s", ErrMalformedListing, object.Key)
		}
		result[object.Key] = object
	}
	return result, nil
}

// newestBaseBackup returns "<server>/<backup ID>" for the latest complete base
// backup in the Barman Cloud layout: one with both its backup.info file and a
// non-empty data archive. backup.info alone describes a backup but holds none
// of the database, so a directory that lost its archive is not restorable.
func newestBaseBackup(objects map[string]Object) string {
	hasInfo := map[string]bool{}
	hasData := map[string]bool{}
	for key, object := range objects {
		parts := strings.Split(key, "/")
		if len(parts) != 4 || parts[1] != "base" || !backupID.MatchString(parts[2]) {
			continue
		}
		backup := parts[0] + "/" + parts[2]
		switch {
		case parts[3] == "backup.info":
			hasInfo[backup] = true
		case dataArchive.MatchString(parts[3]) && object.Size > 0:
			hasData[backup] = true
		}
	}
	newest, newestID := "", ""
	for backup := range hasInfo {
		if !hasData[backup] {
			continue
		}
		_, id, _ := strings.Cut(backup, "/")
		if id > newestID || (id == newestID && backup > newest) {
			newest, newestID = backup, id
		}
	}
	return newest
}

// listingEntry is one line of a listing: an mc object or folder record, or the
// caller's completion record.
type listingEntry struct {
	Status       string `json:"status"`
	Type         string `json:"type"`
	Size         *int64 `json:"size"`
	Key          string `json:"key"`
	ETag         string `json:"etag"`
	SHA256       string `json:"sha256"`
	LastModified string `json:"lastModified"`
	Files        *int   `json:"files"`
	Location     string `json:"location"`
	Started      string `json:"started"`
}

// ParseListing reads `mc ls --json --recursive` output ending in a completion
// record. Any entry that is not a clean success is refused, because a silently
// skipped object would make a partial listing look like a complete one. Keys
// must start at the Barman server directory, so a listing rooted one level too
// high or too low is reported as malformed rather than as a catalogue with no
// backups.
func ParseListing(r io.Reader, location string) (Listing, error) {
	var started time.Time
	objects, err := parseListing(r, location, &started)
	if err != nil {
		return Listing{}, err
	}
	return Listing{Objects: objects, Started: started}, nil
}

// parseListing reads the objects and records the completion record's start
// time, if it has one, in started.
func parseListing(r io.Reader, location string, started *time.Time) ([]Object, error) {
	var objects []Object
	complete := false
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if complete {
			return nil, fmt.Errorf("%w: record after the completion record", ErrMalformedListing)
		}
		var entry listingEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrMalformedListing, err)
		}
		if entry.Status != "success" {
			return nil, fmt.Errorf("%w: status %q", ErrMalformedListing, entry.Status)
		}
		switch entry.Type {
		case "folder":
			continue
		case "listing-complete":
			if entry.Files == nil {
				return nil, fmt.Errorf("%w: completion record without a file count", ErrIncompleteListing)
			}
			if location == "" || entry.Location != location {
				return nil, fmt.Errorf("%w: listed %q, want %q", ErrListingLocation, entry.Location, location)
			}
			if *entry.Files < 0 {
				return nil, fmt.Errorf("%w: negative completion count", ErrMalformedListing)
			}
			if *entry.Files != len(objects) {
				return nil, fmt.Errorf("%w: completion record counts %d files, listing has %d",
					ErrIncompleteListing, *entry.Files, len(objects))
			}
			if entry.Started != "" {
				parsed, err := time.Parse(time.RFC3339Nano, entry.Started)
				if err != nil {
					return nil, fmt.Errorf("%w: completion start: %w", ErrMalformedListing, err)
				}
				*started = parsed
			}
			complete = true
			continue
		}
		modified, err := time.Parse(time.RFC3339Nano, entry.LastModified)
		if entry.Type != "file" || entry.Size == nil || *entry.Size < 0 || entry.ETag == "" ||
			err != nil || !catalogueKey(entry.Key) ||
			(entry.SHA256 != "" && !sha256Hex.MatchString(entry.SHA256)) {
			return nil, fmt.Errorf("%w: entry %q", ErrMalformedListing, entry.Key)
		}
		objects = append(objects, Object{
			Key:          entry.Key,
			Size:         *entry.Size,
			ETag:         entry.ETag,
			SHA256:       entry.SHA256,
			LastModified: modified,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMalformedListing, err)
	}
	if !complete {
		return nil, fmt.Errorf("%w: no completion record", ErrIncompleteListing)
	}
	return objects, nil
}

// catalogueKey accepts a clean relative key of the form
// <server>/base/... or <server>/wals/..., the only trees Barman Cloud writes.
func catalogueKey(key string) bool {
	if key == "" || strings.HasPrefix(key, "/") || path.Clean(key) != key {
		return false
	}
	parts := strings.Split(key, "/")
	return len(parts) >= 3 && parts[0] != "" && (parts[1] == "base" || parts[1] == "wals")
}

// readListing parses one listing file named on the command line.
func readListing(name, location string) (Listing, error) {
	file, err := os.Open(name)
	if err != nil {
		return Listing{}, err
	}
	listing, parseErr := ParseListing(file, location)
	if closeErr := file.Close(); closeErr != nil && parseErr == nil {
		return Listing{}, closeErr
	}
	return listing, parseErr
}

// run dispatches the command line and writes the summary for a passing evaluation.
func run(args []string, stdout io.Writer) error {
	if len(args) == 4 && args[0] == "coverage-multipart-keys" {
		shared, dedicated, err := readCoverageListings(args[1], args[2], args[3])
		if err != nil {
			return err
		}
		keys, err := MultipartKeys(shared.Objects, dedicated.Objects)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if _, err := fmt.Fprintln(stdout, key); err != nil {
				return err
			}
		}
		return nil
	}
	if len(args) == 6 && args[0] == "evaluate-coverage" {
		shared, dedicated, err := readCoverageListings(args[1], args[2], args[3])
		if err != nil {
			return err
		}
		if err := applySumsFile(shared.Objects, args[4]); err != nil {
			return err
		}
		if err := applySumsFile(dedicated.Objects, args[5]); err != nil {
			return err
		}
		summary, err := EvaluateCoverage(shared, dedicated)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(summary)
	}
	return errors.New("usage: evaluate-wedding-backup-coverage coverage-multipart-keys <shared-bucket> <shared> <dedicated> | " +
		"evaluate-coverage <shared-bucket> <shared> <dedicated> <shared-sums> <dedicated-sums>")
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "evaluate-wedding-backup-coverage:", err)
		os.Exit(1)
	}
}
