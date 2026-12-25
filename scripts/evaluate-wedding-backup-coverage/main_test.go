package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	baseInfo = "wedding-db-20260909/base/20260908T030000/backup.info"
	baseData = "wedding-db-20260909/base/20260908T030000/data.tar.gz"
	olderWAL = "wedding-db-20260909/wals/0000000200000001/000000020000000100000003.gz"
	newerWAL = "wedding-db-20260909/wals/0000000300000001/000000030000000100000001.gz"
	lateWAL  = "wedding-db-20260909/wals/0000000300000001/000000030000000100000002.gz"

	sourceLocation      = "platform-backups/" + cataloguePrefix
	destinationLocation = destinationBucket + "/" + cataloguePrefix
)

var (
	runStart     = time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	beforeRun    = runStart.Add(-24 * time.Hour)
	duringTheRun = runStart.Add(5 * time.Minute)

	dataDigest  = strings.Repeat("a", 64)
	otherDigest = strings.Repeat("c", 64)
)

func sourceListing() []Object {
	return []Object{
		{Key: baseInfo, Size: 1200, ETag: "a1", LastModified: beforeRun},
		{Key: baseData, Size: 90_000_000, ETag: "b2-6", SHA256: dataDigest, LastModified: beforeRun},
		{Key: olderWAL, Size: 4000, ETag: "c3", LastModified: beforeRun},
		{Key: newerWAL, Size: 4100, ETag: "d4", LastModified: beforeRun},
	}
}

// A mirror uploads large objects in a different number of parts, so the
// destination carries a different multipart ETag for identical bytes.
func destinationListing() []Object {
	return []Object{
		{Key: baseInfo, Size: 1200, ETag: "a1", LastModified: duringTheRun},
		{Key: baseData, Size: 90_000_000, ETag: "ff-4", SHA256: dataDigest, LastModified: duringTheRun},
		{Key: olderWAL, Size: 4000, ETag: "c3", LastModified: duringTheRun},
		{Key: newerWAL, Size: 4100, ETag: "d4", LastModified: duringTheRun},
	}
}

const modified = `"lastModified":"2026-09-12T10:00:00Z",`

func fileLine(key, extra string) string {
	return `{"status":"success","type":"file",` + modified + `"size":1,"key":"` + key + `","etag":"a"` + extra + `}`
}

func completeLineAt(location string, files int) string {
	return `{"status":"success","type":"listing-complete","location":"` + location + `","files":` + itoa(files) + `}`
}

func completeLine(files int) string {
	return completeLineAt(sourceLocation, files)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for ; n > 0; n /= 10 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
	}
	return string(digits)
}

func TestParseListingReadsMcJSONLines(t *testing.T) {
	input := strings.Join([]string{
		`{"status":"success","type":"file","lastModified":"2026-09-12T10:00:00.123Z","size":1200,"key":"` + baseInfo + `","etag":"a1"}`,
		`{"status":"success","type":"folder","size":0,"key":"wedding-db-20260909/base/"}`,
		`{"status":"success","type":"file","lastModified":"2026-09-12T10:00:00Z","size":4000,"key":"` + olderWAL + `","etag":"c3","sha256":"` + dataDigest + `"}`,
		completeLine(2),
		``,
	}, "\n")
	listing, err := ParseListing(strings.NewReader(input), sourceLocation)
	if err != nil {
		t.Fatalf("ParseListing() = %v, want nil", err)
	}
	if len(listing.Objects) != 2 {
		t.Fatalf("len(objects) = %d, want 2 files and no folders", len(listing.Objects))
	}
	want := Object{Key: olderWAL, Size: 4000, ETag: "c3", SHA256: dataDigest, LastModified: time.Date(2026, 9, 12, 10, 0, 0, 0, time.UTC)}
	if listing.Objects[1] != want {
		t.Fatalf("objects[1] = %+v, want %+v", listing.Objects[1], want)
	}
	if !listing.Started.IsZero() {
		t.Fatalf("Started = %v, want zero for a completion record without a start", listing.Started)
	}
}

func TestParseListingReadsTheStartTime(t *testing.T) {
	input := fileLine(baseInfo, "") + "\n" + completeLineStarted(sourceLocation, 1, "2026-09-13T10:00:00Z")
	listing, err := ParseListing(strings.NewReader(input), sourceLocation)
	if err != nil {
		t.Fatalf("ParseListing() = %v, want nil", err)
	}
	if !listing.Started.Equal(runStart) {
		t.Fatalf("Started = %v, want %v", listing.Started, runStart)
	}
	bad := fileLine(baseInfo, "") + "\n" + completeLineStarted(sourceLocation, 1, "yesterday")
	if _, err := ParseListing(strings.NewReader(bad), sourceLocation); !errors.Is(err, ErrMalformedListing) {
		t.Fatalf("ParseListing(bad start) = %v, want %v", err, ErrMalformedListing)
	}
}

// An empty catalogue still needs a completion record. The parser accepts
// that result so the caller can distinguish a complete empty listing.
func TestParseListingAcceptsACompletedEmptyListing(t *testing.T) {
	listing, err := ParseListing(strings.NewReader(completeLine(0)+"\n"), sourceLocation)
	if err != nil || len(listing.Objects) != 0 {
		t.Fatalf("ParseListing() = %v, %v, want no objects and nil", listing.Objects, err)
	}
}

func TestParseListingRefusesFailedEntries(t *testing.T) {
	tests := map[string]string{
		"error status":            `{"status":"error","type":"file",` + modified + `"size":1,"key":"` + baseInfo + `","etag":"a"}`,
		"not json":                `not json`,
		"absolute key":            fileLine("/"+baseInfo, ""),
		"parent key":              fileLine("wedding-db-20260909/base/../x", ""),
		"negative size":           `{"status":"success","type":"file",` + modified + `"size":-1,"key":"` + baseInfo + `","etag":"a"}`,
		"missing etag":            `{"status":"success","type":"file",` + modified + `"size":1,"key":"` + baseInfo + `"}`,
		"missing last modified":   `{"status":"success","type":"file","size":1,"key":"` + baseInfo + `","etag":"a"}`,
		"listing rooted too high": fileLine("wedding-db/"+baseInfo, ""),
		"listing rooted too low":  fileLine("base/20260908T030000/backup.info", ""),
		"placeholder sha256":      fileLine(baseInfo, `,"sha256":"sha-data"`),
		"short sha256":            fileLine(baseInfo, `,"sha256":"`+strings.Repeat("a", 63)+`"`),
		"uppercase sha256":        fileLine(baseInfo, `,"sha256":"`+strings.Repeat("A", 64)+`"`),
		"record after completion": completeLine(0) + "\n" + fileLine(baseInfo, ""),
		"negative completion":     `{"status":"success","type":"listing-complete","location":"` + sourceLocation + `","files":-1}`,
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if name != "record after completion" && name != "negative completion" && !strings.HasPrefix(input, "not json") {
				input += "\n" + completeLine(1)
			}
			if _, err := ParseListing(strings.NewReader(input), sourceLocation); !errors.Is(err, ErrMalformedListing) {
				t.Fatalf("ParseListing() = %v, want %v", err, ErrMalformedListing)
			}
		})
	}
}

// Raw `mc ls` output has no terminal record, so a listing cut short looks like
// a complete one. Only the wrapper's completion record, written after mc exits
// successfully, proves the listing ran to the end.
func TestParseListingRequiresCompletionProof(t *testing.T) {
	tests := map[string]string{
		"no completion record":          fileLine(baseInfo, "") + "\n" + fileLine(olderWAL, ""),
		"completion count too high":     fileLine(baseInfo, "") + "\n" + completeLine(2),
		"completion count too low":      fileLine(baseInfo, "") + "\n" + fileLine(olderWAL, "") + "\n" + completeLine(1),
		"empty input":                   "",
		"completion without file count": fileLine(baseInfo, "") + "\n" + `{"status":"success","type":"listing-complete","location":"` + sourceLocation + `"}`,
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseListing(strings.NewReader(input), sourceLocation); !errors.Is(err, ErrIncompleteListing) {
				t.Fatalf("ParseListing() = %v, want %v", err, ErrIncompleteListing)
			}
		})
	}
}

// Raw `mc ls` keys carry no bucket, so a complete listing of the wrong bucket
// is indistinguishable from the right one. The completion record names the
// location the wrapper listed, and it must be the one being evaluated.
func TestParseListingBindsTheListingToItsLocation(t *testing.T) {
	tests := map[string]string{
		"listing of another bucket":     fileLine(baseInfo, "") + "\n" + completeLineAt("platform-backups-copy/"+cataloguePrefix, 1),
		"listing of another prefix":     fileLine(baseInfo, "") + "\n" + completeLineAt("platform-backups/cnpg", 1),
		"completion without a location": fileLine(baseInfo, "") + "\n" + `{"status":"success","type":"listing-complete","files":1}`,
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseListing(strings.NewReader(input), sourceLocation); !errors.Is(err, ErrListingLocation) {
				t.Fatalf("ParseListing() = %v, want %v", err, ErrListingLocation)
			}
		})
	}
}

func completeLineStarted(location string, files int, started string) string {
	return `{"status":"success","type":"listing-complete","location":"` + location + `","started":"` + started + `","files":` + itoa(files) + `}`
}

// writeListing writes a listing whose completion record carries started, or no
// start time when started is empty.
func writeListing(t *testing.T, name, location, started string, keys ...string) string {
	t.Helper()
	lines := make([]string, 0, len(keys)+1)
	for _, key := range keys {
		lines = append(lines, fileLine(key, ""))
	}
	if started == "" {
		lines = append(lines, completeLineAt(location, len(keys)))
	} else {
		lines = append(lines, completeLineStarted(location, len(keys), started))
	}
	file := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestWALSegmentOfRequiresTheMatchingLogDirectory(t *testing.T) {
	tests := []struct{ key, want string }{
		{"wedding-db-20260909/wals/0000000300000001/000000030000000100000002.gz", "000000030000000100000002"},
		{"wedding-db-20260909/wals/0000000300000001/000000030000000100000002", "000000030000000100000002"},
		{"wedding-db-20260909/wals/0000000300000009/000000030000000100000002.gz", ""},
		{"wedding-db-20260909/wals/0000000300000001/00000003.history", ""},
		{"wedding-db-20260909/base/20260908T030000/backup.info", ""},
	}
	for _, tt := range tests {
		if got := walSegmentOf(tt.key); got != tt.want {
			t.Fatalf("walSegmentOf(%q) = %q, want %q", tt.key, got, tt.want)
		}
	}
}
