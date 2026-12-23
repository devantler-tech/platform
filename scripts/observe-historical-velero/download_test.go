package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestProtectedDownloadLifecycle(t *testing.T) {
	for _, test := range []struct {
		name           string
		redirect       bool
		badObject      bool
		cancelOnCreate bool
		cleanupFailure bool
		lookupFailure  bool
		unclearCreate  bool
		wrongOwner     bool
		responseStatus int
		responseLength string
		encoding       string
		wantError      string
	}{
		{name: "scoped TLS fetch and exact UID retirement"},
		{name: "blocks redirects", redirect: true, wantError: "BackupContents archive returned HTTP 302"},
		{name: "reports denied object read", responseStatus: http.StatusForbidden, wantError: "BackupContents archive returned HTTP 403"},
		{name: "reports oversized response", responseLength: "67108865", wantError: "BackupContents archive content length exceeds the transfer limit"},
		{name: "reports unexpected encoding without disclosing it", encoding: "private-fixture-header", wantError: "BackupContents archive returned an unsupported content encoding"},
		{name: "blocks different object", badObject: true},
		{name: "cancellation after create still retires the request", cancelOnCreate: true},
		{name: "failed first status read still retires the created request", lookupFailure: true},
		{name: "unreadable create response recovers the owned request", unclearCreate: true},
		{name: "refuses a response for a different invocation", wrongOwner: true},
		{name: "refuses unverified retirement", cleanupFailure: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fetches := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fetches++
				if r.Method != http.MethodGet || r.URL.Path != "/test-bucket/recovery/backups/fixture/fixture.tar.gz" {
					t.Errorf("unexpected archive object request")
				}
				if test.redirect {
					w.Header().Set("Location", "/other")
					w.WriteHeader(http.StatusFound)
					return
				}
				if test.responseStatus != 0 {
					w.WriteHeader(test.responseStatus)
					_, _ = io.WriteString(w, "private-fixture-body")
					return
				}
				if test.responseLength != "" {
					w.Header().Set("Content-Length", test.responseLength)
				}
				if test.encoding != "" {
					w.Header().Set("Content-Encoding", test.encoding)
				}
				_, _ = io.WriteString(w, "archive fixture")
			}))
			defer server.Close()
			now := time.Now().UTC()
			expires := now.Add(10 * time.Minute)
			value := downloadRequest{Kind: "DownloadRequest", APIVersion: "velero.io/v1"}
			value.Metadata = identity{
				Name: "historical-velero-123456789-archive", Namespace: "velero",
				UID: "11111111-2222-3333-4444-555555555555", ResourceVersion: "1",
				Labels: map[string]string{runLabel: "123456789"},
			}
			value.Spec.Target = downloadTarget{"BackupContents", "fixture"}
			value.Status.Phase = "Processed"
			value.Status.Expiration = &expires
			object := "fixture.tar.gz"
			if test.badObject {
				object = "different.tar.gz"
			}
			value.Status.DownloadURL = "https://fixture-storage.example/test-bucket/recovery/backups/fixture/" + object +
				"?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=fixture&X-Amz-Date=" + now.Format("20060102T150405Z") +
				"&X-Amz-Expires=600&X-Amz-SignedHeaders=host&X-Amz-Signature=" + strings.Repeat("a", 64)
			calls := map[string]int{}
			kube := func(callContext context.Context, input []byte, args ...string) ([]byte, error) {
				calls[args[0]]++
				switch args[0] {
				case "create":
					if args[2] != downloads {
						t.Fatal("wrong create endpoint")
					}
					if test.cancelOnCreate {
						cancel()
						return nil, ctx.Err()
					}
					if test.unclearCreate {
						return []byte("{"), nil
					}
					created := downloadRequest{
						Kind: value.Kind, APIVersion: value.APIVersion, Metadata: value.Metadata, Spec: value.Spec,
					}
					if test.wrongOwner {
						created.Metadata.Labels = map[string]string{runLabel: "123456788"}
					}
					return json.Marshal(created)
				case "get":
					if args[2] != downloads+"/"+value.Metadata.Name {
						t.Fatal("wrong request lookup")
					}
					if test.lookupFailure && calls["get"] == 1 {
						return nil, errors.New("transient Kubernetes lookup failure")
					}
					if err := callContext.Err(); err != nil {
						return nil, err
					}
					return json.Marshal(value)
				case "delete":
					if callContext.Err() != nil {
						t.Fatal("cleanup reused the cancelled operation context")
					}
					var body struct{ Preconditions struct{ UID string } }
					if args[1] != "--raw="+downloads+"/"+value.Metadata.Name ||
						json.Unmarshal(input, &body) != nil || body.Preconditions.UID != value.Metadata.UID {
						t.Fatal("retirement lacked the exact object precondition")
					}
					if test.cleanupFailure {
						return nil, errors.New("retirement failure fixture")
					}
					return nil, nil
				case "-n":
					if args[1] != "velero" || args[3] != "downloadrequests.velero.io" || args[4] != value.Metadata.Name {
						t.Fatal("wrong retirement readback")
					}
					return nil, nil
				default:
					t.Fatalf("unexpected Kubernetes command %q", args[0])
					return nil, nil
				}
			}
			scope := nativeScope{}
			scope.Backup.Metadata.Name = "fixture"
			scope.Location.Spec.Config = map[string]string{"s3Url": "https://fixture-storage.example"}
			scope.Location.Spec.ObjectStorage.Bucket = "test-bucket"
			scope.Location.Spec.ObjectStorage.Prefix = "recovery"
			client := server.Client()
			local, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			realTransport := client.Transport
			client.Transport = fixtureTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "fixture-storage.example" {
					t.Fatal("request did not bind the reviewed test origin")
				}
				mapped := req.Clone(req.Context())
				mapped.URL.Host = local.Host
				return realTransport.RoundTrip(mapped)
			})
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			err = readArtifact(ctx, kube, client, scope, "123456789", "BackupContents", "archive", func(input io.Reader) error {
				data, err := io.ReadAll(input)
				if err != nil || string(data) != "archive fixture" {
					return errors.New("wrong scoped content")
				}
				return nil
			})
			if (err != nil) != (test.wantError != "" || test.badObject || test.cleanupFailure || test.cancelOnCreate ||
				test.lookupFailure || test.wrongOwner) {
				t.Fatalf("unexpected result: %v", err)
			}
			if test.wantError != "" && err.Error() != test.wantError {
				t.Fatalf("wrong archive response diagnostic: %v", err)
			}
			reads, deletes := 1, 1
			if test.cancelOnCreate || test.unclearCreate {
				reads++
			}
			if test.wrongOwner {
				reads, deletes = 0, 0
			}
			if fetches > 1 || ((test.badObject || test.cancelOnCreate || test.lookupFailure || test.wrongOwner) && fetches != 0) ||
				calls["create"] != 1 || calls["get"] != reads || calls["delete"] != deletes {
				t.Fatalf("scope or cleanup not enforced: %v", calls)
			}
		})
	}
}

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestEvidenceChecksTheExactMover(t *testing.T) {
	scope := nativeScope{Transfers: []selected{{
		Target:   target{PVC: "claim", Namespace: "fixture", Snapshot: "snapshot"},
		ClaimUID: "original-claim", Volume: "pvc-original", OperationID: "operation", MoverSnapshotID: "original-copy",
		UploadName: "upload", UploadUID: "original-upload", TransferBytes: 512,
	}}}
	scope.Backup.Metadata.Name = "backup"
	scope.Backup.Metadata.UID = "backup-uid"
	scope.Backup.Spec.StorageLocation = "default"
	var pvc, vs, vsc resource
	pvc.Metadata.UID = "original-claim"
	pvc.Spec.VolumeName = "pvc-original"
	pvc.Metadata.Labels = map[string]string{"velero.io/backup-name": "backup"}
	pvc.Metadata.Annotations = map[string]string{uploadNameAnnotation: "velero/upload", snapshotNameAnnotation: "snapshot"}
	vs.Kind = "VolumeSnapshot"
	vsc.Kind = "VolumeSnapshotContent"
	vs.Metadata.UID = "snapshot-uid"
	vs.Metadata.Name = "snapshot"
	vs.Metadata.Namespace = "fixture"
	vs.Metadata.Labels = map[string]string{"velero.io/backup-name": "backup"}
	vs.Spec.Source.PersistentVolumeClaimName = "claim"
	ready := true
	vs.Status.ReadyToUse = &ready
	vsc.Spec.VolumeSnapshotRef.Name = vs.Metadata.Name
	vsc.Spec.VolumeSnapshotRef.Namespace = vs.Metadata.Namespace
	vsc.Spec.VolumeSnapshotRef.UID = vs.Metadata.UID
	vsc.Spec.Source.VolumeHandle = "pvc-original"
	vsc.Spec.Driver = longhornDriver
	vsc.Status.ReadyToUse = &ready
	vsc.Status.SnapshotHandle = "snap://pvc-original/snapshot-11111111-2222-3333-4444-555555555555"
	completed := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)
	var upload dataUpload
	upload.Metadata.UID = "original-upload"
	upload.Metadata.Labels = map[string]string{
		"velero.io/backup-name": "backup", "velero.io/backup-uid": "backup-uid",
		"velero.io/pvc-uid": "original-claim", "velero.io/async-operation-id": "operation",
	}
	upload.Spec.SourcePVC = "claim"
	upload.Spec.SourceNamespace = "fixture"
	upload.Spec.BackupStorageLocation = "default"
	upload.Spec.CSISnapshot.VolumeSnapshot = "snapshot"
	upload.Spec.CSISnapshot.Driver = longhornDriver
	upload.Status.Phase = "Completed"
	upload.Status.SnapshotID = "original-copy"
	upload.Status.CompletionTimestamp = &completed
	upload.Status.Progress.TotalBytes = 512
	upload.Status.Progress.BytesDone = 512
	archive := resources{Claims: []resource{pvc}, Snapshots: []resource{vs}, Contents: []resource{vsc}, uploads: []dataUpload{upload}}
	info := backedVolume{PVName: "pvc-original", PVCName: "claim", PVCNamespace: "fixture",
		BackupMethod: "CSISnapshot", Result: "succeeded", SnapshotDataMoved: true}
	info.SnapshotDataMovementInfo.Phase = "Completed"
	info.SnapshotDataMovementInfo.UploaderType = "kopia"
	info.SnapshotDataMovementInfo.OperationID = "operation"
	info.SnapshotDataMovementInfo.SnapshotHandle = "original-copy"
	info.SnapshotDataMovementInfo.RetainedSnapshot = "snapshot"
	info.SnapshotDataMovementInfo.Size = 512
	if _, err := matchEvidence(archive, []backedVolume{info}, scope); err != nil {
		t.Fatal(err)
	}
	t.Run("Velero 1.18.4 CSI mover index", func(t *testing.T) {
		sparse := info
		sparse.Result = ""
		sparse.SnapshotDataMovementInfo.SnapshotHandle = ""
		sparse.SnapshotDataMovementInfo.RetainedSnapshot = ""
		sparse.SnapshotDataMovementInfo.Size = 0
		if _, err := matchEvidence(archive, []backedVolume{sparse}, scope); err != nil {
			t.Fatal("the completed native and archived transfer should qualify a sparse index", err)
		}
		sparse.Result = "failed"
		if _, err := matchEvidence(archive, []backedVolume{sparse}, scope); err == nil {
			t.Fatal("an explicit failure in the index was ignored")
		}
		sparse.Result = ""
		sparse.SnapshotDataMovementInfo.Size = 511
		if _, err := matchEvidence(archive, []backedVolume{sparse}, scope); err == nil {
			t.Fatal("a conflicting transferred size in the index was ignored")
		}
	})
	for _, variant := range []struct {
		name   string
		change func(*dataUpload)
	}{
		{name: "different archived upload identity", change: func(value *dataUpload) { value.Metadata.UID = "other-uid" }},
		{name: "unfinalized archived upload", change: func(value *dataUpload) { value.Status.Phase = "InProgress" }},
		{name: "different archived mover snapshot", change: func(value *dataUpload) { value.Status.SnapshotID = "other-copy" }},
		{name: "partial archived transfer", change: func(value *dataUpload) { value.Status.Progress.BytesDone-- }},
	} {
		t.Run(variant.name, func(t *testing.T) {
			changed := upload
			variant.change(&changed)
			archive.uploads[0] = changed
			if _, err := matchEvidence(archive, []backedVolume{info}, scope); err == nil {
				t.Fatal("invalid archived DataUpload was accepted")
			}
		})
	}
	archive.uploads[0] = upload
	archive.Snapshots[0] = resource{}
	if _, err := matchEvidence(archive, []backedVolume{info}, scope); err == nil {
		t.Fatal("detached content without its snapshot was accepted")
	}
	archive.Contents[0] = resource{}
	if _, err := matchEvidence(archive, []backedVolume{info}, scope); err != nil {
		t.Fatal("the data mover archive should qualify its specific upload without CSI objects")
	}
	archive.Claims[0].Metadata.Annotations[uploadNameAnnotation] = "velero/other"
	if _, err := matchEvidence(archive, []backedVolume{info}, scope); err == nil {
		t.Fatal("an archived PVC that named another upload was accepted")
	}
	archive.Claims[0].Metadata.Annotations[uploadNameAnnotation] = "velero/upload"
	info.SnapshotDataMovementInfo.SnapshotHandle = "other-copy"
	if _, err := matchEvidence(archive, []backedVolume{info}, scope); err == nil {
		t.Fatal("unrelated mover snapshot was accepted")
	}
}
