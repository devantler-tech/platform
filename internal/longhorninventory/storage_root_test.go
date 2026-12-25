package longhorninventory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	machine "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func storageRootEntry(name string, dir bool) *machine.FileInfo {
	item := nativeEntry(name, dir)
	item.Name = strings.Replace(item.Name, ReplicaRoot, StorageRoot, 1)
	return item
}

func TestStorageRootObservationReportsPresenceWithoutInventingReplicaEntries(t *testing.T) {
	api := fileAPI{list: func(_ context.Context, r *machine.ListRequest) (grpc.ServerStreamingClient[machine.FileInfo], error) {
		if r.Root != StorageRoot || r.RecursionDepth != 1 {
			t.Fatal("root observation escaped its fixed parent path")
		}
		return &fileStream{items: []*machine.FileInfo{storageRootEntry(".", true), storageRootEntry("engine-binaries", true), storageRootEntry("private-data-canary", true)}, err: io.EOF}, nil
	}}
	listing, err := (Native{API: api, Target: "10.0.0.8"}).ListStorageRoot(context.Background())
	if err != nil || !listing.Complete || len(listing.Entries) != 3 {
		t.Fatal("complete parent directory was not observed:", err)
	}
	report, err := AnalyzeStorageRoot(listing)
	if err != nil || report.ReplicaEntryPresent || report.ReplicaDirectoryPresent || !report.EngineBinariesPresent || report.OtherEntries != 1 || len(report.Digest) != 64 {
		t.Fatal("parent presence metadata was lost:", err)
	}
	encoded, _ := json.Marshal(report)
	if strings.Contains(string(encoded), "private-data-canary") || strings.Contains(string(encoded), "EmptyAndAccounted") {
		t.Fatal("root metadata exposed names or claimed replica/reset clearance")
	}
	listing.Entries = append(listing.Entries, Entry{Name: "replicas", Mode: 0600})
	report, err = AnalyzeStorageRoot(listing)
	if err != nil || !report.ReplicaEntryPresent || report.ReplicaDirectoryPresent {
		t.Fatal("a file named replicas was represented as an absent path")
	}
}

func TestNativeFailureCodesRemainClosedAndNeverExposeProviderText(t *testing.T) {
	for _, test := range []struct {
		name, code         string
		apiErr, errorAtEnd error
		items              []*machine.FileInfo
	}{
		{name: "not found", code: "not-found", apiErr: status.Error(codes.NotFound, "private-path")},
		{name: "permission", code: "permission", apiErr: status.Error(codes.PermissionDenied, "private-path")},
		{name: "stream not found", code: "not-found", errorAtEnd: status.Error(codes.NotFound, "private-path")},
		{name: "stream permission", code: "permission", errorAtEnd: status.Error(codes.PermissionDenied, "private-path")},
		{name: "partial", code: "stream", errorAtEnd: errors.New("private-path"), items: []*machine.FileInfo{nativeEntry(".", true)}},
		{name: "wrapped EOF", code: "stream", errorAtEnd: errors.Join(io.EOF, errors.New("private-path")), items: []*machine.FileInfo{nativeEntry(".", true)}},
		{name: "entry error", code: "entry-error", errorAtEnd: io.EOF, items: []*machine.FileInfo{{Error: "private-path"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := fileAPI{list: func(context.Context, *machine.ListRequest) (grpc.ServerStreamingClient[machine.FileInfo], error) {
				if test.apiErr != nil {
					return nil, test.apiErr
				}
				return &fileStream{items: test.items, err: test.errorAtEnd}, nil
			}}
			listing, err := (Native{API: api, Target: "10.0.0.8"}).ListReplicas(context.Background())
			if err == nil || listing.Complete || FailureCode(err) != test.code || strings.Contains(err.Error(), "private-path") {
				t.Fatal("native failure was accepted, unclassified or leaked:", err, FailureCode(err))
			}
		})
	}
	if FailureCode(errors.New("not-found private-path")) != "unknown" {
		t.Fatal("provider-controlled error text selected a diagnostic class")
	}
}

// A refusal must name what the storage root holds besides its unused cache
// directories, yet the report's serialized and digested form must not change.
func TestStorageRootNamesUnexpectedChildrenOnlyOutsideItsSerializedForm(t *testing.T) {
	long := strings.Repeat("x", 65)
	dir := uint32(os.ModeDir | 0o755)
	listing := Listing{Complete: true, Entries: []Entry{{Name: ".", Mode: dir, IsDir: true}, {Name: "engine-binaries", Mode: dir, IsDir: true},
		{Name: "metadata", Mode: dir, IsDir: true}, {Name: "unix-domain-socket", Mode: dir, IsDir: true}, {Name: "logs", Mode: 0o600},
		{Name: ".lock", Mode: dir, IsDir: true}, {Name: "longhorn-disk.cfg", Mode: 0o600}, {Name: "a b", Mode: 0o600}, {Name: long, Mode: dir, IsDir: true}}}
	report, err := AnalyzeStorageRoot(listing)
	if err != nil {
		t.Fatal(err)
	}
	digest := func(name string) string {
		sum := sha256.Sum256([]byte(name))
		return "#" + hex.EncodeToString(sum[:4])
	}
	want := []string{"dir:.lock", "file:" + digest("a b"), "file:logs", "file:longhorn-disk.cfg", "dir:" + digest(long)}
	if strings.Join(report.Unexpected, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected children were %q, want %q", report.Unexpected, want)
	}
	if strings.Contains(strings.Join(report.Unexpected, "|"), "a b") || strings.Contains(strings.Join(report.Unexpected, "|"), long) {
		t.Fatal("a name Longhorn does not define reached the refusal")
	}
	encoded, err := json.Marshal(report)
	if err != nil || strings.Contains(string(encoded), "longhorn-disk.cfg") || strings.Contains(string(encoded), ".lock") ||
		strings.Contains(string(encoded), "Unexpected") {
		t.Fatal("the refusal names reached the serialized report")
	}
	plain := report
	plain.Unexpected = nil
	if again, _ := json.Marshal(plain); string(again) != string(encoded) {
		t.Fatal("the names changed the serialized report")
	}
	listing.Entries = []Entry{{Name: ".", Mode: dir, IsDir: true}, {Name: "engine-binaries", Mode: dir, IsDir: true}, {Name: "logs", Mode: dir, IsDir: true}}
	if report, err = AnalyzeStorageRoot(listing); err != nil || len(report.Unexpected) != 0 {
		t.Fatal("known cache directories were named as unexpected:", report.Unexpected, err)
	}
}

func TestStorageRootRecognizesInstanceManagerStateOnlyAsADirectory(t *testing.T) {
	dir := uint32(os.ModeDir | 0o755)
	cache := []Entry{{Name: ".", Mode: dir, IsDir: true}}
	for _, name := range []string{"engine-binaries", "logs", "metadata", "unix-domain-socket"} {
		cache = append(cache, Entry{Name: name, Mode: dir, IsDir: true})
	}
	before, err := AnalyzeStorageRoot(Listing{Complete: true, Entries: cache})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(before)
	if err != nil || before.InstanceManagerStatePresent || strings.Contains(string(encoded), "InstanceManager") {
		t.Fatalf("a root without instance manager state changed its serialized form: %s %v", encoded, err)
	}

	report, err := AnalyzeStorageRoot(Listing{Complete: true, Entries: append(slices.Clone(cache), Entry{Name: "instance-manager", Mode: dir, IsDir: true})})
	if err != nil || !report.InstanceManagerStatePresent || report.Directories != 5 || report.OtherEntries != 0 || report.Files != 0 || len(report.Unexpected) != 0 {
		t.Fatalf("instance manager state directory was not recognized: %+v %v", report, err)
	}

	report, err = AnalyzeStorageRoot(Listing{Complete: true, Entries: append(slices.Clone(cache), Entry{Name: "instance-manager", Mode: 0o600})})
	if err != nil || report.InstanceManagerStatePresent || report.Files != 1 || strings.Join(report.Unexpected, "|") != "file:instance-manager" {
		t.Fatalf("a file named instance-manager was recognized as state: %+v %v", report, err)
	}
}
