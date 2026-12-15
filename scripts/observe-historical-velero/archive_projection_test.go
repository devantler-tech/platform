package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestSelectedMetadataOnly(t *testing.T) {
	targets, entries := sample()
	for _, name := range []string{"normal", "preferred-version duplicate", "data mover omits transient CSI objects", "upload duplicate", "conflicting upload", "missing upload", "case-aliased upload", "conflict", "symlink", "missing", "missing bound content", "corrupt"} {
		t.Run(name, func(t *testing.T) {
			input := append([]member(nil), entries...)
			switch name {
			case "preferred-version duplicate":
				duplicate := input[0]
				duplicate.name = strings.Replace(duplicate.name, "/namespaces/", "/v1-preferredversion/namespaces/", 1)
				input = append(input, duplicate)
			case "upload duplicate", "conflicting upload":
				duplicate := input[3]
				duplicate.name = strings.Replace(duplicate.name, "/v2alpha1-preferredversion", "", 1)
				if name == "conflicting upload" {
					duplicate.body = strings.Replace(duplicate.body, "original-copy", "different-copy", 1)
				}
				input = append(input, duplicate)
			case "missing upload":
				input = append(input[:3], input[4:]...)
			case "case-aliased upload":
				input[3].body = strings.Replace(input[3].body, "snapshotID", "SnapshotID", 1)
			case "conflict":
				conflict := input[0]
				conflict.body = strings.Replace(conflict.body, "unique-1", "foreign-uid", 1)
				input = append(input, conflict)
			case "symlink":
				input[0].symlink = true
			case "missing":
				input = input[1:]
			case "missing bound content":
				input = append(input[:2], input[3:]...)
			case "data mover omits transient CSI objects":
				input = nil
				for _, item := range entries {
					if strings.HasPrefix(item.name, "resources/persistentvolumeclaims/") ||
						strings.HasPrefix(item.name, "resources/datauploads.velero.io/") {
						input = append(input, item)
					}
				}
			}
			archive := makeArchive(t, input)
			if name == "corrupt" {
				archive[len(archive)-5] ^= 0xff
			}
			got, err := readSelected(bytes.NewReader(archive), targets)
			if name != "normal" && name != "preferred-version duplicate" && name != "upload duplicate" &&
				name != "data mover omits transient CSI objects" {
				if err == nil {
					t.Fatal("wrong archive was accepted")
				}
				return
			}
			if err != nil || len(got.Claims) != 4 || len(got.Snapshots) != 4 || len(got.Contents) != 4 || len(got.uploads) != 4 {
				t.Fatalf("complete metadata did not qualify: %v", err)
			}
			if name == "data mover omits transient CSI objects" {
				for i := range got.Snapshots {
					if got.Snapshots[i].Kind != "" || got.Contents[i].Status.SnapshotHandle != "" {
						t.Fatal("omitted CSI objects yielded snapshot provenance")
					}
				}
			}
			data, _ := json.Marshal(got)
			if bytes.Contains(data, []byte("discard-me")) {
				t.Fatal("an unrelated field escaped the projection")
			}
		})
	}
}

type member struct {
	name, body string
	symlink    bool
}

func sample() ([]selected, []member) {
	var targets []selected
	var files []member
	for i := 1; i <= 4; i++ {
		pvc, vs, vsc := fmt.Sprintf("claim-%d", i), fmt.Sprintf("snapshot-%d", i), fmt.Sprintf("content-%d", i)
		upload := fmt.Sprintf("upload-%d", i)
		targets = append(targets, selected{Target: target{PVC: pvc, Namespace: "fixture", Snapshot: vs}, UploadName: upload})
		files = append(files, member{name: "resources/persistentvolumeclaims/namespaces/fixture/" + pvc + ".json",
			body: fmt.Sprintf(`{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":%q,"namespace":"fixture","uid":"unique-%d","annotations":{"unrelated":"discard-me"}}}`, pvc, i)},
			member{name: "resources/volumesnapshots.snapshot.storage.k8s.io/v1-preferredversion/namespaces/fixture/" + vs + ".json",
				body: fmt.Sprintf(`{"apiVersion":"snapshot.storage.k8s.io/v1","kind":"VolumeSnapshot","metadata":{"name":%q,"namespace":"fixture"},"status":{"boundVolumeSnapshotContentName":%q}}`, vs, vsc)},
			member{name: "resources/volumesnapshotcontents.snapshot.storage.k8s.io/cluster/" + vsc + ".json",
				body: fmt.Sprintf(`{"apiVersion":"snapshot.storage.k8s.io/v1","kind":"VolumeSnapshotContent","metadata":{"name":%q}}`, vsc)},
			member{name: "resources/datauploads.velero.io/v2alpha1-preferredversion/namespaces/velero/" + upload + ".json",
				body: fmt.Sprintf(`{"apiVersion":"velero.io/v2alpha1","kind":"DataUpload","metadata":{"name":%q,"namespace":"velero","uid":"11111111-2222-3333-4444-%012d"},"status":{"snapshotID":"original-copy","path":"discard-me"}}`, upload, i)})
	}
	files = append(files, member{name: "resources/secrets/namespaces/fixture/irrelevant.json", body: "discard-me"})
	return targets, files
}

func makeArchive(t *testing.T, files []member) []byte {
	t.Helper()
	var result bytes.Buffer
	gz := gzip.NewWriter(&result)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		hdr := &tar.Header{Name: f.name, Typeflag: tar.TypeReg, Size: int64(len(f.body)), Mode: 0600}
		if f.symlink {
			hdr.Typeflag = tar.TypeSymlink
			hdr.Size = 0
			hdr.Linkname = "elsewhere"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if !f.symlink {
			if _, err := tw.Write([]byte(f.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return result.Bytes()
}
