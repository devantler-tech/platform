package longhorninventory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// StorageRoot is the fixed Longhorn data root ListStorageRoot observes.
const StorageRoot = "/var/lib/longhorn"

// StorageRootReport counts the storage root's children, records which known
// Longhorn directories are present, and commits to the listing by digest.
type StorageRootReport struct {
	Directories, Files, OtherEntries                                                                  int
	ReplicaEntryPresent, ReplicaDirectoryPresent                                                      bool
	EngineBinariesPresent, MetadataPresent, LogsPresent, BackingImagesPresent, SocketDirectoryPresent bool
	Digest                                                                                            string
	// InstanceManagerStatePresent records the V2 instance manager's host state
	// directory, which holds its SPDK CPU-isolation mask and no volume data. It
	// is omitted while false, so a report without it serializes as before.
	InstanceManagerStatePresent bool `json:",omitempty"`
	// Unexpected classifies the children that are not a known cache directory,
	// for a refusal message only: it is never serialized or digested.
	Unexpected []string `json:"-"`
}

// longhornRootNames are the Longhorn-defined storage-root children a refusal
// may name verbatim. Any other child is named only by its kind and a short
// digest, so no other node-derived name reaches a log.
var longhornRootNames = []string{".lock", "backing-images", "engine-binaries", "instance-manager", "logs", "longhorn-disk.cfg", "metadata", "replicas", "unix-domain-socket"}

// cacheDirectoryNames are the storage-root directories that hold no volume data.
var cacheDirectoryNames = []string{"engine-binaries", "instance-manager", "logs", "metadata", "unix-domain-socket"}

// classifiedEntryName names a child by kind and either its Longhorn-defined
// name or the first four bytes of its name's SHA-256 digest.
func classifiedEntryName(entry Entry) string {
	kind := "file"
	if entry.IsDir {
		kind = "dir"
	}
	if slices.Contains(longhornRootNames, entry.Name) {
		return kind + ":" + entry.Name
	}
	digest := sha256.Sum256([]byte(entry.Name))
	return kind + ":#" + hex.EncodeToString(digest[:4])
}

// ListStorageRoot lists the immediate children of StorageRoot.
func (n Native) ListStorageRoot(ctx context.Context) (Listing, error) {
	return n.listFixedRoot(ctx, StorageRoot)
}

// AnalyzeStorageRoot qualifies a complete storage-root listing and reduces it
// to a StorageRootReport.
func AnalyzeStorageRoot(listing Listing) (StorageRootReport, error) {
	entries, _, err := normalizedEntries(listing)
	if err != nil {
		return StorageRootReport{}, err
	}
	slices.SortFunc(entries, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
	report := StorageRootReport{}
	for _, entry := range entries {
		if entry.Name == "." {
			continue
		}
		if entry.IsDir {
			report.Directories++
		} else {
			report.Files++
		}
		if !entry.IsDir || !slices.Contains(cacheDirectoryNames, entry.Name) {
			report.Unexpected = append(report.Unexpected, classifiedEntryName(entry))
		}
		switch entry.Name {
		case "replicas":
			report.ReplicaEntryPresent = true
			report.ReplicaDirectoryPresent = entry.IsDir
		case "engine-binaries":
			report.EngineBinariesPresent = entry.IsDir
		case "metadata":
			report.MetadataPresent = entry.IsDir
		case "logs":
			report.LogsPresent = entry.IsDir
		case "backing-images":
			report.BackingImagesPresent = entry.IsDir
		case "unix-domain-socket":
			report.SocketDirectoryPresent = entry.IsDir
		case "instance-manager":
			report.InstanceManagerStatePresent = entry.IsDir
		default:
			report.OtherEntries++
		}
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		return StorageRootReport{}, errNative
	}
	digest := sha256.Sum256(encoded)
	report.Digest = hex.EncodeToString(digest[:])
	return report, nil
}

type nativeFailure struct{ code string }

func (e nativeFailure) Error() string {
	return "native file observation held [reason=" + FailureCode(e) + "]"
}
func (nativeFailure) Unwrap() error { return errNative }

// FailureCode returns the package-authored class of an observation failure,
// or "unknown". Only these classifications enter logs. Transport messages and
// file-error strings never select a diagnostic class or grant missing-path proof.
func FailureCode(err error) string {
	var failure nativeFailure
	if !errors.As(err, &failure) {
		return "unknown"
	}
	switch failure.code {
	case "request", "transport", "not-found", "permission", "unimplemented", "stream", "bounds", "metadata", "entry-error", "entry-shape", "structure", "block-client", "block-list", "block-shape", "block-change",
		"ephemeral-partition", "ephemeral-size", "ephemeral-placement", "ephemeral-encryption", "ephemeral-uuid":
		return failure.code
	}
	return "unknown"
}
