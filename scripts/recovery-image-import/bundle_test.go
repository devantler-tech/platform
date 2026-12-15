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

func TestBundleVerifiesBuildKitAttestations(t *testing.T) {
	cases := []struct {
		name   string
		change func(*descriptor, *imageDocument)
	}{
		{name: "attestation before its platform image"},
		{name: "runnable platform", change: func(entry *descriptor, _ *imageDocument) {
			entry.Platform = &platform{OS: "linux", Architecture: "amd64"}
		}},
		{name: "non-sibling subject", change: func(entry *descriptor, doc *imageDocument) {
			subject := *doc.Config
			subject.Data = nil
			doc.Subject = &subject
			entry.Annotations["vnd.docker.reference.digest"] = doc.Subject.Digest
		}},
		{name: "unbound annotation", change: func(entry *descriptor, doc *imageDocument) {
			entry.Annotations["vnd.docker.reference.digest"] = doc.Config.Digest
		}},
		{name: "different inline config", change: func(_ *descriptor, doc *imageDocument) {
			doc.Config.Data = []byte("[]")
		}},
		{name: "executable layer", change: func(_ *descriptor, doc *imageDocument) {
			doc.Layers[0].MediaType = "application/vnd.oci.image.layer.v1.tar+gzip"
		}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := imageFixture(t, "amd64")
			put := func(mediaType string, raw []byte) descriptor {
				t.Helper()
				digest := digestBytes(raw)
				if err := f.blobs.WriteFile(digest, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				f.data.Artifacts = append(f.data.Artifacts, asset{Kind: "oci", Name: "sha256:" + digest, SHA256: digest})
				return descriptor{MediaType: mediaType, Digest: "sha256:" + digest, Size: int64(len(raw))}
			}
			putDocument := func(doc imageDocument) descriptor {
				t.Helper()
				raw, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				return put(doc.MediaType, raw)
			}
			var index imageDocument
			raw, err := f.blobs.ReadFile(strings.TrimPrefix(f.root.Digest, "sha256:"))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &index); err != nil {
				t.Fatal(err)
			}
			subject := index.Manifests[0]
			subject.Platform = nil
			config := put(ociEmpty, []byte("{}"))
			config.Data = []byte("{}")
			statement := put(inToto, []byte(`{"predicateType":"https://slsa.dev/provenance/v1"}`))
			doc := imageDocument{
				SchemaVersion: 2, MediaType: ociManifest, ArtifactType: attestation,
				Subject: &subject, Config: &config, Layers: []descriptor{statement},
			}
			metadata := descriptor{
				Platform: &platform{OS: "unknown", Architecture: "unknown"},
				Annotations: map[string]string{
					"vnd.docker.reference.type": "attestation-manifest", "vnd.docker.reference.digest": subject.Digest,
				},
			}
			if test.change != nil {
				test.change(&metadata, &doc)
			}
			entry := putDocument(doc)
			entry.Platform, entry.Annotations = metadata.Platform, metadata.Annotations
			index.Manifests = append([]descriptor{entry}, index.Manifests...)
			root := putDocument(index)
			repository, _, _ := strings.Cut(f.ref, "@")
			for i := range f.data.Artifacts {
				if f.data.Artifacts[i].Kind == "image" {
					f.data.Artifacts[i].SHA256 = strings.TrimPrefix(root.Digest, "sha256:")
				}
			}
			bundle, err := newArchive(f.blobs, f.data, repository+"@"+root.Digest, "amd64")
			if test.change != nil {
				if err == nil {
					t.Fatal("accepted an invalid attestation")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, executable := bundle.platforms[entry.Digest]; executable {
				t.Fatal("counted an attestation as an executable platform")
			}
			for _, retained := range []descriptor{entry, config, statement} {
				if _, exists := bundle.entries[retained.Digest]; !exists {
					t.Fatalf("dropped an attestation blob %s", retained.Digest)
				}
			}
		})
	}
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
