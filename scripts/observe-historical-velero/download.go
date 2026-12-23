package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const downloads = veleroAPI + "downloadrequests"
const runLabel = "devantler.tech/historical-archive-run"

type downloadTarget struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type downloadRequest struct {
	Kind       string   `json:"kind"`
	APIVersion string   `json:"apiVersion"`
	Metadata   identity `json:"metadata"`
	Spec       struct {
		Target downloadTarget `json:"target"`
	} `json:"spec"`
	Status struct {
		Phase       string     `json:"phase"`
		Expiration  *time.Time `json:"expiration"`
		DownloadURL string     `json:"downloadURL"`
	} `json:"status"`
}

type backedVolume struct {
	PVName                   string `json:"pvName"`
	PVCName                  string `json:"pvcName"`
	PVCNamespace             string `json:"pvcNamespace"`
	BackupMethod             string `json:"backupMethod"`
	Result                   string `json:"result"`
	Skipped                  bool   `json:"skipped"`
	SnapshotDataMoved        bool   `json:"snapshotDataMoved"`
	SnapshotDataMovementInfo struct {
		Phase            string `json:"phase"`
		UploaderType     string `json:"uploaderType"`
		OperationID      string `json:"operationID"`
		SnapshotHandle   string `json:"snapshotHandle"`
		RetainedSnapshot string `json:"retainedSnapshot"`
		Size             int64  `json:"size"`
	} `json:"snapshotDataMovementInfo"`
}

type observation struct {
	SourceSHA               string         `json:"sourceSHA"`
	BackupName              string         `json:"backupName"`
	BackupUID               string         `json:"backupUID"`
	Expiration              time.Time      `json:"expiration"`
	Archive                 resources      `json:"archive"`
	BackedVolumes           []backedVolume `json:"backedVolumes"`
	NativeTransfers         []selected     `json:"nativeTransfers"`
	ArchivedCSIHandles      int            `json:"archivedCSIHandles"`
	VerifiedArchivedUploads int            `json:"verifiedArchivedUploads"`
	StorageWrites           int            `json:"storageWrites"`
	RestoreVerified         bool           `json:"restoreVerified"`
}

func ownedRequest(found downloadRequest, name, run string, requested downloadTarget) bool {
	return found.Kind == "DownloadRequest" && found.APIVersion == "velero.io/v1" &&
		matchIdentity(found.Metadata, name, "velero") && found.Metadata.Labels[runLabel] == run &&
		found.Spec.Target == requested
}

func openDownloadRequest(ctx context.Context, call kubeCall, name, run string, target downloadTarget) (downloadRequest, error) {
	if ctx.Err() != nil {
		return downloadRequest{}, errors.New("download was cancelled before it started")
	}
	manifest := map[string]any{
		"apiVersion": "velero.io/v1", "kind": "DownloadRequest",
		"metadata": map[string]any{"name": name, "namespace": "velero", "labels": map[string]string{runLabel: run}},
		"spec":     map[string]any{"target": target},
	}
	raw, _ := json.Marshal(manifest)
	created, createErr := call(ctx, raw, "create", "--raw", downloads, "-f", "-")
	if createErr == nil {
		request, err := decodeNativeEvidence[downloadRequest](created)
		if err == nil {
			if !ownedRequest(request, name, run, target) {
				return downloadRequest{}, errors.New("download creation response belongs to a different invocation")
			}
			return request, nil
		}
	}
	// A lost or unreadable create response can follow a persisted request.
	// Recover its identity with the same run and target under a cleanup context.
	lookup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 18*time.Second)
	defer cancel()
	request, err := kubeRead[downloadRequest](lookup, call, downloads+"/"+name)
	if err != nil || !ownedRequest(request, name, run, target) {
		return downloadRequest{}, errors.New("download creation could not be verified")
	}
	return request, nil
}

func removeDownloadRequest(ctx context.Context, call kubeCall, request downloadRequest) error {
	body, _ := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "DeleteOptions",
		"preconditions": map[string]string{"uid": request.Metadata.UID},
	})
	if _, err := call(ctx, body, "delete", "--raw="+downloads+"/"+request.Metadata.Name, "-f", "-"); err != nil {
		return errors.New("owned download request retirement did not succeed")
	}
	left, err := call(ctx, nil, "-n", "velero", "get", "downloadrequests.velero.io", request.Metadata.Name, "--ignore-not-found", "-o", "json")
	if err != nil || len(bytes.TrimSpace(left)) != 0 {
		return errors.New("owned download request absence is unverified")
	}
	return nil
}

func readArtifact(ctx context.Context, call kubeCall, client *http.Client, scope nativeScope, run, kind, suffix string, read func(io.Reader) error) (err error) {
	name := "historical-velero-" + run + "-" + suffix
	target := downloadTarget{Kind: kind, Name: scope.Backup.Metadata.Name}
	owner, err := openDownloadRequest(ctx, call, name, run, target)
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
		defer cancel()
		err = errors.Join(err, removeDownloadRequest(cleanup, call, owner))
	}()
	poll, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	processed, err := waitForDownload(poll, call, owner, name, run, target)
	if err != nil {
		return err
	}
	bsl := scope.Location.Spec
	signed, err := approvedArchiveURL(processed.Status.DownloadURL, bsl.Config["s3Url"], bsl.ObjectStorage.Bucket, bsl.ObjectStorage.Prefix, target.Name, kind, time.Now().UTC())
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, signed.String(), nil)
	if err != nil {
		return errors.New("approved archive request could not be constructed")
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("approved archive object could not be read")
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = errors.New("approved archive response could not be closed")
		}
	}()
	limit := int64(64 << 20)
	if kind == "BackupVolumeInfos" {
		limit = 8 << 20
	}
	// Report only fixed categories and numeric status, never the signed URL,
	// the response headers or the object store's error body.
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s archive returned HTTP %d", kind, resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return fmt.Errorf("%s archive content length exceeds the transfer limit", kind)
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		return fmt.Errorf("%s archive returned an unsupported content encoding", kind)
	}
	bounded := &io.LimitedReader{R: resp.Body, N: limit + 1}
	if err := read(bounded); err != nil {
		return err
	}
	if bounded.N <= 0 {
		return errors.New("archive response exceeded the transfer limit")
	}
	return nil
}

func waitForDownload(ctx context.Context, call kubeCall, owner downloadRequest, name, run string, target downloadTarget) (downloadRequest, error) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		current, err := kubeRead[downloadRequest](ctx, call, downloads+"/"+name)
		if err != nil || !ownedRequest(current, name, run, target) || current.Metadata.UID != owner.Metadata.UID {
			return downloadRequest{}, errors.New("owned download identity changed before retrieval")
		}
		if current.Status.Phase == "Processed" {
			now := time.Now().UTC()
			if current.Status.Expiration == nil || !current.Status.Expiration.After(now) ||
				current.Status.Expiration.After(now.Add(10*time.Minute+15*time.Second)) {
				return downloadRequest{}, errors.New("archive capability expiry is invalid")
			}
			return current, nil
		}
		select {
		case <-ctx.Done():
			return downloadRequest{}, errors.New("owned download did not become ready in time")
		case <-tick.C:
		}
	}
}

func readVolumeInfo(input io.Reader) ([]backedVolume, error) {
	gz, err := gzip.NewReader(input)
	if err != nil {
		return nil, errors.New("volume information is not a valid gzip document")
	}
	defer func() { _ = gz.Close() }() // Reads through EOF verify the checksum.
	const limit = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(gz, limit+1))
	var values []backedVolume
	if err != nil || len(raw) > limit || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &values) != nil {
		return nil, errors.New("volume information is missing or ambiguous")
	}
	return values, nil
}

func matchEvidence(archive resources, infos []backedVolume, scope nativeScope) ([]backedVolume, error) {
	held := errors.New("archived CSI identity and completed mover receipt did not match the retained source")
	if len(archive.Claims) != len(scope.Transfers) || len(archive.Snapshots) != len(scope.Transfers) ||
		len(archive.Contents) != len(scope.Transfers) || len(archive.uploads) != len(scope.Transfers) {
		return nil, held
	}
	result := make([]backedVolume, 0, len(scope.Transfers))
	for i, current := range scope.Transfers {
		pvc, vs, vsc := archive.Claims[i], archive.Snapshots[i], archive.Contents[i]
		if pvc.Metadata.UID != current.ClaimUID || pvc.Spec.VolumeName != current.Volume ||
			pvc.Metadata.Labels["velero.io/backup-name"] != scope.Backup.Metadata.Name ||
			pvc.Metadata.Annotations[uploadNameAnnotation] != "velero/"+current.UploadName ||
			pvc.Metadata.Annotations[snapshotNameAnnotation] != current.Target.Snapshot ||
			!validArchivedUpload(archive.uploads[i], current, scope.Backup) ||
			!validArchivedCSI(vs, vsc, current, scope.Backup.Metadata.Name) {
			return nil, held
		}
		count := 0
		for _, info := range infos {
			if info.PVName != current.Volume || info.PVCName != current.Target.PVC || info.PVCNamespace != current.Target.Namespace {
				continue
			}
			count++
			move := info.SnapshotDataMovementInfo
			// Velero 1.18.4 can leave the result, handle, size and retained
			// snapshot empty in this index. The matched archived DataUpload
			// above must still prove the exact snapshot and all transferred bytes.
			if info.Skipped || info.BackupMethod != "CSISnapshot" || (info.Result != "" && info.Result != "succeeded") ||
				!info.SnapshotDataMoved || move.Phase != "Completed" || move.UploaderType != "kopia" ||
				move.OperationID != current.OperationID ||
				(move.SnapshotHandle != "" && move.SnapshotHandle != current.MoverSnapshotID) ||
				(move.RetainedSnapshot != "" && move.RetainedSnapshot != current.Target.Snapshot) ||
				(move.Size != 0 && move.Size != current.TransferBytes) {
				return nil, held
			}
			result = append(result, info)
		}
		if count != 1 {
			return nil, held
		}
	}
	return result, nil
}

func validArchivedUpload(upload dataUpload, current selected, parent backup) bool {
	labels := upload.Metadata.Labels
	return upload.Metadata.UID == current.UploadUID && labels["velero.io/backup-uid"] == parent.Metadata.UID &&
		labels["velero.io/backup-name"] == parent.Metadata.Name && labels["velero.io/pvc-uid"] == current.ClaimUID &&
		labels["velero.io/async-operation-id"] == current.OperationID && upload.Spec.SourcePVC == current.Target.PVC &&
		upload.Spec.SourceNamespace == current.Target.Namespace && upload.Spec.BackupStorageLocation == parent.Spec.StorageLocation &&
		upload.Spec.CSISnapshot.Driver == longhornDriver && upload.Spec.CSISnapshot.VolumeSnapshot == current.Target.Snapshot &&
		upload.Status.Phase == "Completed" && upload.Status.CompletionTimestamp != nil &&
		upload.Status.SnapshotID == current.MoverSnapshotID && upload.Status.Progress.TotalBytes == current.TransferBytes &&
		upload.Status.Progress.BytesDone == current.TransferBytes
}

func validArchivedCSI(vs, vsc resource, current selected, backupName string) bool {
	if vs.Kind == "" && vsc.Kind == "" {
		return true
	}
	handle := vsc.Status.SnapshotHandle
	annotation := vs.Metadata.Annotations["velero.io/csi-volumesnapshot-handle"]
	return vs.Kind == "VolumeSnapshot" && vsc.Kind == "VolumeSnapshotContent" &&
		vs.Spec.Source.PersistentVolumeClaimName == current.Target.PVC &&
		vs.Metadata.Labels["velero.io/backup-name"] == backupName &&
		vs.Metadata.UID != "" && vsc.Spec.VolumeSnapshotRef.UID == vs.Metadata.UID &&
		vsc.Spec.VolumeSnapshotRef.Namespace == vs.Metadata.Namespace && vsc.Spec.VolumeSnapshotRef.Name == vs.Metadata.Name &&
		vsc.Spec.Driver == longhornDriver && vsc.Spec.Source.VolumeHandle == current.Volume &&
		vs.Status.ReadyToUse != nil && *vs.Status.ReadyToUse && vsc.Status.ReadyToUse != nil && *vsc.Status.ReadyToUse &&
		qualifiedSnapshotHandle(handle, current.Volume) && (annotation == "" || annotation == handle)
}

func qualifiedSnapshotHandle(handle, volume string) bool {
	point, ok := strings.CutPrefix(handle, "snap://"+volume+"/snapshot-")
	return ok && uuid.MatchString(point)
}

func observe(ctx context.Context, call kubeCall, request input, run string) (observation, error) {
	scope, err := requireActiveScope(ctx, call, request, time.Now().UTC())
	if err != nil {
		return observation{}, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 90 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var archive resources
	err = readArtifact(ctx, call, client, scope, run, "BackupContents", "archive", func(input io.Reader) error {
		var readErr error
		archive, readErr = readSelected(input, scope.Transfers)
		return readErr
	})
	if err != nil {
		return observation{}, err
	}
	var infos []backedVolume
	err = readArtifact(ctx, call, client, scope, run, "BackupVolumeInfos", "index", func(input io.Reader) error {
		var readErr error
		infos, readErr = readVolumeInfo(input)
		return readErr
	})
	if err != nil {
		return observation{}, err
	}
	qualified, err := matchEvidence(archive, infos, scope)
	if err != nil {
		return observation{}, err
	}
	after, err := requireActiveScope(ctx, call, request, time.Now().UTC())
	scope.Backup.Metadata.ResourceVersion = ""
	after.Backup.Metadata.ResourceVersion = ""
	scope.Location.Metadata.ResourceVersion = ""
	after.Location.Metadata.ResourceVersion = ""
	if err != nil || !reflect.DeepEqual(scope, after) {
		return observation{}, errors.New("the backup, object store or retained transfer identities changed")
	}
	archivedHandles := 0
	for _, content := range archive.Contents {
		if content.Status.SnapshotHandle != "" {
			archivedHandles++
		}
	}
	return observation{BackupName: scope.Backup.Metadata.Name, BackupUID: scope.Backup.Metadata.UID,
		Expiration: scope.Backup.Status.Expiration, Archive: archive, BackedVolumes: qualified,
		NativeTransfers: scope.Transfers, ArchivedCSIHandles: archivedHandles, VerifiedArchivedUploads: len(archive.uploads)}, nil
}
