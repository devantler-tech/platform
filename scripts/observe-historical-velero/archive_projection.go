package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const maxRecord = 1 << 20
const maxInflated = 256 << 20
const maxMembers = 250000

var dnsName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?$`)

const uploadNameAnnotation = "velero.io/data-upload-name"
const snapshotNameAnnotation = "velero.io/volume-snapshot-name"

var archiveMembers = map[string][]string{
	"":                       {"apiVersion", "kind", "metadata", "spec", "status"},
	"metadata":               {"name", "namespace", "uid", "labels", "annotations"},
	"spec":                   {"volumeName", "driver", "source", "volumeSnapshotRef"},
	"spec.source":            {"persistentVolumeClaimName", "volumeHandle"},
	"spec.volumeSnapshotRef": {"name", "namespace", "uid"},
	"status":                 {"readyToUse", "boundVolumeSnapshotContentName", "snapshotHandle"},
}

var archiveUploadMembers = map[string][]string{
	"":                 {"apiVersion", "kind", "metadata", "spec", "status"},
	"metadata":         {"name", "namespace", "uid", "resourceVersion", "deletionTimestamp", "labels"},
	"spec":             {"sourceNamespace", "sourcePVC", "backupStorageLocation", "csiSnapshot"},
	"spec.csiSnapshot": {"driver", "volumeSnapshot"},
	"status":           {"phase", "snapshotID", "completionTimestamp", "progress"},
	"status.progress":  {"totalBytes", "bytesDone"},
}

type target struct {
	PVC       string `json:"pvc"`
	Namespace string `json:"namespace"`
	Snapshot  string `json:"snapshot"`
}

type resource struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace,omitempty"`
		UID         string            `json:"uid,omitempty"`
		Labels      map[string]string `json:"labels,omitempty"`
		Annotations map[string]string `json:"annotations,omitempty"`
	} `json:"metadata"`
	Spec struct {
		VolumeName string `json:"volumeName,omitempty"`
		Driver     string `json:"driver,omitempty"`
		Source     struct {
			PersistentVolumeClaimName string `json:"persistentVolumeClaimName,omitempty"`
			VolumeHandle              string `json:"volumeHandle,omitempty"`
		} `json:"source"`
		VolumeSnapshotRef struct {
			Name      string `json:"name,omitempty"`
			Namespace string `json:"namespace,omitempty"`
			UID       string `json:"uid,omitempty"`
		} `json:"volumeSnapshotRef"`
	} `json:"spec"`
	Status struct {
		ReadyToUse                     *bool  `json:"readyToUse,omitempty"`
		BoundVolumeSnapshotContentName string `json:"boundVolumeSnapshotContentName,omitempty"`
		SnapshotHandle                 string `json:"snapshotHandle,omitempty"`
	} `json:"status"`
}

type resources struct {
	Claims    []resource `json:"claims"`
	Snapshots []resource `json:"snapshots"`
	Contents  []resource `json:"contents"`
	uploads   []dataUpload
}

type key struct{ kind, namespace, name string }

func archiveKey(name string) (key, bool) {
	parts := strings.Split(name, "/")
	if len(parts) < 4 || parts[0] != "resources" {
		return key{}, false
	}
	resourceType, tail := parts[1], parts[2:]
	version := "v1-preferredversion"
	if resourceType == "datauploads.velero.io" {
		version = "v2alpha1-preferredversion"
	}
	if tail[0] == version {
		tail = tail[1:]
	}
	var k key
	switch {
	case resourceType == "persistentvolumeclaims" && len(tail) == 3 && tail[0] == "namespaces":
		k = key{"PersistentVolumeClaim", tail[1], tail[2]}
	case resourceType == "volumesnapshots.snapshot.storage.k8s.io" && len(tail) == 3 && tail[0] == "namespaces":
		k = key{"VolumeSnapshot", tail[1], tail[2]}
	case resourceType == "datauploads.velero.io" && len(tail) == 3 && tail[0] == "namespaces" && tail[1] == "velero":
		k = key{"DataUpload", tail[1], tail[2]}
	case resourceType == "volumesnapshotcontents.snapshot.storage.k8s.io" && len(tail) == 2 && tail[0] == "cluster":
		k = key{"VolumeSnapshotContent", "", tail[1]}
	default:
		return key{}, false
	}
	stem, hasSuffix := strings.CutSuffix(k.name, ".json")
	k.name = stem
	return k, hasSuffix && dnsName.MatchString(stem) && (k.namespace == "" || dnsName.MatchString(k.namespace))
}

func readSelected(input io.Reader, transfers []selected) (resources, error) {
	var result resources
	if len(transfers) != 4 {
		return result, errors.New("four explicit historical selections required")
	}
	want := map[key]bool{}
	for _, transfer := range transfers {
		t := transfer.Target
		if !dnsName.MatchString(t.Namespace) || !dnsName.MatchString(t.PVC) ||
			!dnsName.MatchString(t.Snapshot) || !dnsName.MatchString(transfer.UploadName) {
			return result, errors.New("invalid selection")
		}
		want[key{"PersistentVolumeClaim", t.Namespace, t.PVC}] = true
		want[key{"VolumeSnapshot", t.Namespace, t.Snapshot}] = true
		want[key{"DataUpload", "velero", transfer.UploadName}] = true
	}
	if len(want) != 12 {
		return result, errors.New("duplicate selection")
	}
	compressed := bufio.NewReader(input)
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return result, errors.New("backup is not a readable gzip archive")
	}
	defer func() { _ = gz.Close() }() // Reads through EOF verify the checksum.
	gz.Multistream(false)
	bounded := &io.LimitedReader{R: gz, N: maxInflated + 1}
	tr := tar.NewReader(bounded)
	records := map[key]resource{}
	uploads := map[key]dataUpload{}
	for member := 0; ; member++ {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil || member >= maxMembers || bounded.N <= 0 {
			return result, errors.New("archive is incomplete or exceeds the scan bound")
		}
		k, ok := archiveKey(hdr.Name)
		if !ok || (!want[k] && k.kind != "VolumeSnapshotContent") {
			continue
		}
		if hdr.Typeflag != tar.TypeReg || hdr.Size < 1 || hdr.Size > maxRecord {
			return result, errors.New("selected archive member is invalid")
		}
		member, err := io.ReadAll(tr)
		if err != nil {
			return result, errors.New("selected archive metadata is incomplete")
		}
		if k.kind == "DataUpload" {
			var upload dataUpload
			if strictjson.Validate(member, archiveUploadMembers) != nil || json.Unmarshal(member, &upload) != nil ||
				upload.Kind != k.kind || upload.APIVersion != "velero.io/v2alpha1" ||
				upload.Metadata.Name != k.name || upload.Metadata.Namespace != k.namespace ||
				!uuid.MatchString(upload.Metadata.UID) || upload.Metadata.DeletionTimestamp != nil {
				return result, errors.New("selected archived DataUpload is invalid")
			}
			if previous, found := uploads[k]; found && !reflect.DeepEqual(previous, upload) {
				return result, errors.New("conflicting duplicate archived DataUpload records")
			}
			uploads[k] = upload
			continue
		}
		var record resource
		if strictjson.Validate(member, archiveMembers) != nil || json.Unmarshal(member, &record) != nil {
			return result, errors.New("selected archive metadata is not a single JSON record")
		}
		apiVersion := "snapshot.storage.k8s.io/v1"
		if k.kind == "PersistentVolumeClaim" {
			apiVersion = "v1"
		}
		if record.Kind != k.kind || record.APIVersion != apiVersion || record.Metadata.Name != k.name || record.Metadata.Namespace != k.namespace {
			return result, errors.New("archive member identity disagrees with its path")
		}
		if len(records) >= 2048 {
			return result, errors.New("backup metadata population exceeds the scan bound")
		}
		for annotation := range record.Metadata.Annotations {
			if annotation != "velero.io/csi-volumesnapshot-handle" && annotation != uploadNameAnnotation && annotation != snapshotNameAnnotation {
				delete(record.Metadata.Annotations, annotation)
			}
		}
		for label := range record.Metadata.Labels {
			if label != "velero.io/backup-name" {
				delete(record.Metadata.Labels, label)
			}
		}
		if prior, found := records[k]; found {
			if !sameRecord(prior, record) {
				return result, errors.New("conflicting duplicate archive records")
			}
			continue
		}
		records[k] = record
	}
	if err := verifyTarPadding(bounded); err != nil {
		return result, errors.New("archive checksum, trailing data or scan bound is invalid")
	}
	if _, err := compressed.Peek(1); err != io.EOF {
		return result, errors.New("compressed backup has trailing data")
	}
	contentSeen := map[string]bool{}
	for _, transfer := range transfers {
		t := transfer.Target
		upload, okUpload := uploads[key{"DataUpload", "velero", transfer.UploadName}]
		pvc, okPVC := records[key{"PersistentVolumeClaim", t.Namespace, t.PVC}]
		snap, okSnapshot := records[key{"VolumeSnapshot", t.Namespace, t.Snapshot}]
		contentKey := snap.Status.BoundVolumeSnapshotContentName
		content, okContent := records[key{"VolumeSnapshotContent", "", contentKey}]
		if !okPVC || !okUpload {
			return resources{}, errors.New("selected archived claim or DataUpload is absent")
		}
		result.uploads = append(result.uploads, upload)
		// Velero data-mover backups can omit both transient CSI objects. Keep
		// the pair empty so that upload provenance cannot imply a CSI handle.
		if okSnapshot {
			if !okContent || contentSeen[contentKey] {
				return resources{}, errors.New("selected archived snapshot has no unique bound content")
			}
			contentSeen[contentKey] = true
		}
		result.Claims = append(result.Claims, pvc)
		result.Snapshots = append(result.Snapshots, snap)
		result.Contents = append(result.Contents, content)
	}
	return result, nil
}

func verifyTarPadding(bounded *io.LimitedReader) error {
	var block [512]byte
	for {
		n, err := bounded.Read(block[:])
		if slices.ContainsFunc(block[:n], func(value byte) bool { return value != 0 }) || bounded.N <= 0 {
			return errors.New("unexpected trailing data")
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func sameRecord(left, right resource) bool {
	a, _ := json.Marshal(left)
	b, _ := json.Marshal(right)
	return slices.Equal(a, b)
}
