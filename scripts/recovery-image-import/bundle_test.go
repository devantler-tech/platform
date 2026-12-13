package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fixture struct {
	blobs *os.Root
	data  catalog
	ref   string
	layer descriptor
	root  descriptor
}

func imageFixture(t *testing.T, arch string) fixture {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	f := fixture{blobs: root}
	put := func(mediaType string, raw []byte) descriptor {
		t.Helper()
		digest := digestBytes(raw)
		if err := root.WriteFile(digest, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		f.data.Artifacts = append(f.data.Artifacts, asset{Kind: "oci", Name: "sha256:" + digest, SHA256: digest})
		return descriptor{MediaType: mediaType, Digest: "sha256:" + digest, Size: int64(len(raw))}
	}
	asJSON := func(value any) []byte {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	f.layer = put("application/vnd.oci.image.layer.v1.tar+gzip", []byte("synthetic image layer"))
	manifest := func(platformArch string) descriptor {
		config := put("application/vnd.oci.image.config.v1+json",
			asJSON(platform{OS: "linux", Architecture: platformArch}))
		image := put(ociManifest, asJSON(imageDocument{
			MediaType: ociManifest, SchemaVersion: 2, Config: &config, Layers: []descriptor{f.layer},
		}))
		image.Platform = &platform{OS: "linux", Architecture: platformArch}
		return image
	}
	leaf := manifest(arch)
	f.root = put(ociIndex, asJSON(imageDocument{
		MediaType: ociIndex, SchemaVersion: 2, Manifests: []descriptor{leaf, manifest("s390x")},
	}))
	const repository = "mirror.example.invalid/recovery/openbao"
	f.ref = repository + "@" + f.root.Digest
	f.data.Artifacts = append(f.data.Artifacts, asset{Kind: "image", Name: repository, SHA256: strings.TrimPrefix(f.root.Digest, "sha256:")})
	return f
}

func TestBundlePreservesSignedRootAndName(t *testing.T) {
	f := imageFixture(t, "amd64")
	bundle, err := newArchive(f.blobs, f.data, f.ref, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	var output, replay bytes.Buffer
	if err := bundle.writeTo(&output); err != nil {
		t.Fatal(err)
	}
	if err := bundle.writeTo(&replay); err != nil || !bytes.Equal(output.Bytes(), replay.Bytes()) {
		t.Fatal("bundle is not reproducible", err)
	}
	reader := tar.NewReader(&output)
	members := map[string][]byte{}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		contents, err := io.ReadAll(reader)
		if err != nil || header.Typeflag != tar.TypeReg || members[header.Name] != nil {
			t.Fatal("invalid OCI tar member", err)
		}
		members[header.Name] = contents
	}
	var index imageDocument
	if err := json.Unmarshal(members["index.json"], &index); err != nil || len(index.Manifests) != 1 {
		t.Fatal("invalid outer index", err)
	}
	entry := index.Manifests[0]
	if entry.Digest != f.root.Digest || entry.Annotations["io.containerd.image.name"] != f.ref {
		t.Fatal("import would change the approved name or digest")
	}
	for path, content := range members {
		if digest, isBlob := strings.CutPrefix(path, "blobs/sha256/"); isBlob && digestBytes(content) != digest {
			t.Fatal("tar member does not match the exact blob digest")
		}
	}
	if len(members) != 8 {
		t.Fatalf("want two metadata files and six blobs across both platforms, got %d", len(members))
	}
}

func TestBundleRefusesUnverifiedContent(t *testing.T) {
	for _, name := range []string{"wrong architecture", "unsigned layer", "modified layer", "linked layer", "wrong repository"} {
		t.Run(name, func(t *testing.T) {
			f := imageFixture(t, "amd64")
			key := strings.TrimPrefix(f.layer.Digest, "sha256:")
			architecture := "amd64"
			switch name {
			case "wrong architecture":
				architecture = "arm64"
			case "unsigned layer":
				f.data.Artifacts = f.data.Artifacts[1:]
			case "modified layer":
				if err := f.blobs.WriteFile(key, []byte("different image layer"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "linked layer":
				if err := f.blobs.Rename(key, "some-other-blob"); err != nil {
					t.Fatal(err)
				}
				if err := f.blobs.Symlink(filepath.Base("some-other-blob"), key); err != nil {
					t.Fatal(err)
				}
			case "wrong repository":
				f.ref = strings.ReplaceAll(f.ref, "/openbao@", "/other@")
			}
			if _, err := newArchive(f.blobs, f.data, f.ref, architecture); err == nil {
				t.Fatal("accepted a bundle outside the authenticated image graph")
			}
		})
	}
}
