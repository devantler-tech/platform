package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const program = "observe-historical-velero"
const veleroAPI = "/apis/velero.io/v1/namespaces/velero/"
const longhornAPI = "/apis/longhorn.io/v1beta2/namespaces/longhorn-system/"
const longhornDriver = "driver.longhorn.io"

var uuid = regexp.MustCompile(`^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
var sha256Hex = regexp.MustCompile(`^[a-f0-9]{64}$`)
var sourceSHA = regexp.MustCompile(`^[a-f0-9]{40}$`)
var runIDPattern = regexp.MustCompile(`^[1-9][0-9]{8,18}$`)

type kubeCall func(context.Context, []byte, ...string) ([]byte, error)

type identity struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	UID               string            `json:"uid"`
	ResourceVersion   string            `json:"resourceVersion"`
	DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
	Labels            map[string]string `json:"labels"`
}

type backup struct {
	Metadata identity `json:"metadata"`
	Spec     struct {
		StorageLocation  string `json:"storageLocation"`
		SnapshotMoveData bool   `json:"snapshotMoveData"`
	} `json:"spec"`
	Status struct {
		Phase      string    `json:"phase"`
		Expiration time.Time `json:"expiration"`
	} `json:"status"`
}

type storageLocation struct {
	Metadata identity `json:"metadata"`
	Spec     struct {
		Provider      string            `json:"provider"`
		Config        map[string]string `json:"config"`
		ObjectStorage struct {
			Bucket string `json:"bucket"`
			Prefix string `json:"prefix"`
		} `json:"objectStorage"`
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

type dataUpload struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Metadata   identity `json:"metadata"`
	Spec       struct {
		SourceNamespace       string `json:"sourceNamespace"`
		SourcePVC             string `json:"sourcePVC"`
		BackupStorageLocation string `json:"backupStorageLocation"`
		CSISnapshot           struct {
			Driver         string `json:"driver"`
			VolumeSnapshot string `json:"volumeSnapshot"`
		} `json:"csiSnapshot"`
	} `json:"spec"`
	Status struct {
		Phase               string     `json:"phase"`
		SnapshotID          string     `json:"snapshotID"`
		CompletionTimestamp *time.Time `json:"completionTimestamp"`
		Progress            struct {
			TotalBytes int64 `json:"totalBytes"`
			BytesDone  int64 `json:"bytesDone"`
		} `json:"progress"`
	} `json:"status"`
}

type uploadList struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Continue string `json:"continue"`
	} `json:"metadata"`
	Items []dataUpload `json:"items"`
}

type persistentVolume struct {
	Metadata identity `json:"metadata"`
	Spec     struct {
		PersistentVolumeReclaimPolicy string   `json:"persistentVolumeReclaimPolicy"`
		ClaimRef                      identity `json:"claimRef"`
		CSI                           struct {
			Driver       string `json:"driver"`
			VolumeHandle string `json:"volumeHandle"`
		} `json:"csi"`
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

type longhornVolume struct {
	Metadata identity `json:"metadata"`
	Spec     struct {
		DataEngine string `json:"dataEngine"`
		NodeID     string `json:"nodeID"`
	} `json:"spec"`
	Status struct {
		State         string `json:"state"`
		CurrentNodeID string `json:"currentNodeID"`
	} `json:"status"`
}

type input struct {
	backupDigest    string
	transferDigests []string
}

type selected struct {
	Target          target
	ClaimUID        string
	Volume          string
	VolumeUID       string
	LonghornUID     string
	UploadUID       string
	UploadName      string
	OperationID     string
	MoverSnapshotID string
	TransferBytes   int64
}

type nativeScope struct {
	Backup    backup
	Location  storageLocation
	Transfers []selected
}

func parseArgs(args []string) (input, error) {
	if len(args) != 5 || !sha256Hex.MatchString(args[0]) {
		return input{}, errors.New("expected the reviewed backup digest and four transfer digests")
	}
	digests := slices.Clone(args[1:])
	slices.Sort(digests)
	for i, digest := range digests {
		if !sha256Hex.MatchString(digest) || (i > 0 && digests[i-1] == digest) {
			return input{}, errors.New("invalid or duplicate transfer digest")
		}
	}
	return input{args[0], digests}, nil
}

func kubeCommand(ctx context.Context, payload []byte, args ...string) ([]byte, error) {
	args = append([]string{"--context=admin@prod", "--request-timeout=16s"}, args...)
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	if payload != nil {
		cmd.Stdin = bytes.NewReader(payload)
	}
	response := new(responseBuffer)
	cmd.Stdout, cmd.Stderr = response, io.Discard
	if err := cmd.Run(); err != nil {
		return nil, errors.New("native request failed")
	}
	return response.Bytes(), nil
}

type responseBuffer struct{ bytes.Buffer }

func (b *responseBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 4<<20 {
		return 0, errors.New("native request exceeds its size bound")
	}
	return b.Buffer.Write(p)
}

func kubeRead[T any](ctx context.Context, call kubeCall, path string) (T, error) {
	raw, err := call(ctx, nil, "get", "--raw", path)
	if err != nil {
		var zero T
		return zero, err
	}
	return decodeNativeEvidence[T](raw)
}

func decodeNativeEvidence[T any](raw []byte) (T, error) {
	var result T
	if strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &result) != nil {
		return result, errors.New("native evidence is not an unambiguous JSON document")
	}
	return result, nil
}

func matchIdentity(id identity, name, namespace string) bool {
	return id.Name == name && id.Namespace == namespace && uuid.MatchString(id.UID) && id.ResourceVersion != "" && id.DeletionTimestamp == nil
}

func requireActiveScope(ctx context.Context, call kubeCall, request input, now time.Time) (nativeScope, error) {
	held := errors.New("archive source does not match the live backup and retained source selection")
	parent, err := selectParent(ctx, call, request.backupDigest)
	if err != nil || !matchIdentity(parent.Metadata, parent.Metadata.Name, "velero") ||
		parent.Status.Phase != "Completed" || !parent.Status.Expiration.After(now) ||
		!parent.Spec.SnapshotMoveData || !dnsName.MatchString(parent.Spec.StorageLocation) {
		return nativeScope{}, held
	}
	location, err := kubeRead[storageLocation](ctx, call, veleroAPI+"backupstoragelocations/"+parent.Spec.StorageLocation)
	if err != nil || !matchIdentity(location.Metadata, parent.Spec.StorageLocation, "velero") ||
		location.Status.Phase != "Available" || location.Spec.Provider != "aws" || location.Spec.Config["s3ForcePathStyle"] != "true" {
		return nativeScope{}, held
	}
	locator := url.Values{"limit": {"200"}, "labelSelector": {"velero.io/backup-uid=" + parent.Metadata.UID}}
	listing, err := kubeRead[uploadList](ctx, call, "/apis/velero.io/v2alpha1/namespaces/velero/datauploads?"+locator.Encode())
	if err != nil || listing.Kind != "DataUploadList" || listing.Metadata.Continue != "" || len(listing.Items) > 200 {
		return nativeScope{}, held
	}
	result := nativeScope{Backup: parent, Location: location}
	seen := map[string]bool{}
	for _, upload := range listing.Items {
		digest := sha256.Sum256([]byte(upload.Metadata.UID))
		commitment := hex.EncodeToString(digest[:])
		if !slices.Contains(request.transferDigests, commitment) {
			continue
		}
		match, err := verifyTransfer(ctx, call, parent, upload)
		if err != nil || seen[match.ClaimUID] {
			return nativeScope{}, held
		}
		seen[match.ClaimUID] = true
		result.Transfers = append(result.Transfers, match)
	}
	if len(result.Transfers) != len(request.transferDigests) {
		return nativeScope{}, held
	}
	slices.SortFunc(result.Transfers, func(a, b selected) int { return strings.Compare(a.Volume, b.Volume) })
	return result, nil
}

func selectParent(ctx context.Context, call kubeCall, digest string) (backup, error) {
	list, err := kubeRead[struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Continue string `json:"continue"`
		} `json:"metadata"`
		Items []backup `json:"items"`
	}](ctx, call, veleroAPI+"backups?limit=200")
	if err != nil || list.Kind != "BackupList" || list.Metadata.Continue != "" || len(list.Items) > 200 {
		return backup{}, errors.New("incomplete Velero backup inventory")
	}
	var selected []backup
	for _, item := range list.Items {
		identity := item.Metadata
		if !dnsName.MatchString(identity.Name) || !uuid.MatchString(identity.UID) {
			continue
		}
		hash := sha256.Sum256([]byte(identity.UID + "\n" + identity.Name))
		if hex.EncodeToString(hash[:]) == digest {
			selected = append(selected, item)
		}
	}
	if len(selected) != 1 {
		return backup{}, errors.New("the committed backup identity is absent or ambiguous")
	}
	return selected[0], nil
}

func verifyTransfer(ctx context.Context, call kubeCall, parent backup, upload dataUpload) (selected, error) {
	held := errors.New("historical data upload is not bound to retained original storage")
	labels := upload.Metadata.Labels
	pvcUID, operation := labels["velero.io/pvc-uid"], labels["velero.io/async-operation-id"]
	selection := target{upload.Spec.SourcePVC, upload.Spec.SourceNamespace, upload.Spec.CSISnapshot.VolumeSnapshot}
	if !dnsName.MatchString(upload.Metadata.Name) || !matchIdentity(upload.Metadata, upload.Metadata.Name, "velero") ||
		labels["velero.io/backup-uid"] != parent.Metadata.UID || labels["velero.io/backup-name"] != parent.Metadata.Name ||
		upload.Spec.BackupStorageLocation != parent.Spec.StorageLocation || upload.Status.Phase != "Completed" ||
		upload.Status.CompletionTimestamp == nil || upload.Status.SnapshotID == "" ||
		upload.Status.Progress.TotalBytes <= 0 || upload.Status.Progress.TotalBytes != upload.Status.Progress.BytesDone ||
		operation == "" || !uuid.MatchString(pvcUID) ||
		!dnsName.MatchString(selection.PVC) || !dnsName.MatchString(selection.Namespace) || !dnsName.MatchString(selection.Snapshot) ||
		upload.Spec.CSISnapshot.Driver != longhornDriver {
		return selected{}, held
	}
	volumeName := "pvc-" + pvcUID
	pv, err := kubeRead[persistentVolume](ctx, call, "/api/v1/persistentvolumes/"+volumeName)
	if err != nil || !matchIdentity(pv.Metadata, volumeName, "") || pv.Status.Phase != "Bound" || pv.Spec.PersistentVolumeReclaimPolicy != "Retain" ||
		pv.Spec.ClaimRef.UID != pvcUID || pv.Spec.ClaimRef.Name != selection.PVC || pv.Spec.ClaimRef.Namespace != selection.Namespace ||
		pv.Spec.CSI.Driver != longhornDriver || pv.Spec.CSI.VolumeHandle != volumeName {
		return selected{}, held
	}
	lh, err := kubeRead[longhornVolume](ctx, call, longhornAPI+"volumes/"+volumeName)
	if err != nil || !matchIdentity(lh.Metadata, volumeName, "longhorn-system") || lh.Spec.DataEngine != "v1" ||
		lh.Status.State != "detached" || lh.Spec.NodeID != "" || lh.Status.CurrentNodeID != "" {
		return selected{}, held
	}
	return selected{Target: selection, ClaimUID: pvcUID, Volume: volumeName, VolumeUID: pv.Metadata.UID,
		LonghornUID: lh.Metadata.UID, UploadUID: upload.Metadata.UID, UploadName: upload.Metadata.Name,
		OperationID: operation, MoverSnapshotID: upload.Status.SnapshotID, TransferBytes: upload.Status.Progress.TotalBytes}, nil
}

func main() {
	source := os.Getenv("GITHUB_SHA")
	if os.Getenv("GITHUB_REPOSITORY") != "devantler-tech/platform" || os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" ||
		os.Getenv("GITHUB_REF") != "refs/heads/main" || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		os.Getenv("GITHUB_WORKFLOW_REF") != "devantler-tech/platform/.github/workflows/observe-historical-velero.yaml@refs/heads/main" ||
		os.Getenv("PROD_OPERATION") != program || !runIDPattern.MatchString(os.Getenv("GITHUB_RUN_ID")) ||
		!sourceSHA.MatchString(source) {
		refuse(errors.New("this operation requires its guarded main workflow"))
	}
	request, err := parseArgs(os.Args[1:])
	if err != nil {
		refuse(err)
	}
	signalContext, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(signalContext, 4*time.Minute)
	defer cancel()
	result, err := observe(ctx, kubeCommand, request, os.Getenv("GITHUB_RUN_ID"))
	if err != nil {
		refuse(err)
	}
	result.SourceSHA = source
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		refuse(errors.New("cannot write scoped archive evidence"))
	}
}

func refuse(err error) {
	fmt.Fprintf(os.Stderr, "HISTORICAL_VELERO_METADATA=HELD %s\n", err)
	os.Exit(2)
}
