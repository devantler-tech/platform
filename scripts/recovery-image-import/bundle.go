package main

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const (
	ociIndex       = "application/vnd.oci.image.index.v1+json"
	ociManifest    = "application/vnd.oci.image.manifest.v1+json"
	ociEmpty       = "application/vnd.oci.empty.v1+json"
	dockerIndex    = "application/vnd.docker.distribution.manifest.list.v2+json"
	dockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	attestation    = "application/vnd.docker.attestation.manifest.v1+json"
	inToto         = "application/vnd.in-toto+json"
	maxMetadata    = 2 << 20
	maxBlobs       = 4096
	maxDepth       = 8
)

var (
	checksumPattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	referencePattern = regexp.MustCompile(`^[a-z0-9]+([.-][a-z0-9]+)*(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)+@sha256:[a-f0-9]{64}$`)
	errBundle        = errors.New("unverified image bundle")
)

type asset struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

type catalog struct {
	Artifacts []asset `json:"artifacts"`
}

type platform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
}

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	URLs        []string          `json:"urls,omitempty"`
	Data        []byte            `json:"data,omitempty"`
	Platform    *platform         `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type imageDocument struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	ArtifactType  string       `json:"artifactType,omitempty"`
	Manifests     []descriptor `json:"manifests,omitempty"`
	Config        *descriptor  `json:"config,omitempty"`
	Layers        []descriptor `json:"layers,omitempty"`
	Subject       *descriptor  `json:"subject,omitempty"`
}

type archive struct {
	root         descriptor
	ref          string
	blobs        *os.Root
	admitted     map[string]bool
	entries      map[string]descriptor
	platforms    map[string]platform
	attestations map[string]descriptor
}

func readJSON(r io.Reader, limit int64, destination any) error {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > limit ||
		strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, destination) != nil {
		return errBundle
	}
	return nil
}

func newArchive(blobs *os.Root, data catalog, ref, architecture string) (*archive, error) {
	if !referencePattern.MatchString(ref) || len(ref) > 320 || architecture != "amd64" && architecture != "arm64" {
		return nil, errBundle
	}
	repository, digest, _ := strings.Cut(ref, "@")
	result := &archive{
		blobs: blobs, ref: ref, admitted: map[string]bool{},
		entries: map[string]descriptor{}, platforms: map[string]platform{},
		attestations: map[string]descriptor{},
	}
	matches := 0
	for _, entry := range data.Artifacts {
		if !checksumPattern.MatchString(entry.SHA256) {
			return nil, errBundle
		}
		result.admitted["sha256:"+entry.SHA256] = true
		if entry.Kind == "image" && entry.Name == repository {
			if "sha256:"+entry.SHA256 != digest {
				return nil, errBundle
			}
			matches++
		}
	}
	if matches != 1 {
		return nil, errBundle
	}
	f, size, err := result.openBlob(digest)
	if err != nil {
		return nil, err
	}
	var document imageDocument
	err = readJSON(f, maxMetadata, &document)
	_ = f.Close()
	if err != nil {
		return nil, err
	}
	result.root = descriptor{Digest: digest, Size: size, MediaType: document.MediaType}
	if err = result.visit(result.root, 0); err != nil {
		return nil, err
	}
	matching := 0
	for _, item := range result.platforms {
		if item.OS == "linux" && item.Architecture == architecture {
			matching++
		}
	}
	if matching != 1 {
		return nil, errBundle
	}
	return result, nil
}

func (a *archive) openBlob(digest string) (*os.File, int64, error) {
	key, found := strings.CutPrefix(digest, "sha256:")
	if !found || !checksumPattern.MatchString(key) || !a.admitted[digest] {
		return nil, 0, errBundle
	}
	info, err := a.blobs.Lstat(key)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return nil, 0, errBundle
	}
	f, err := a.blobs.Open(key)
	if err != nil {
		return nil, 0, errBundle
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || info.Size() != opened.Size() {
		_ = f.Close()
		return nil, 0, errBundle
	}
	return f, info.Size(), nil
}

func (a *archive) verifyBlob(entry descriptor, metadata any) error {
	f, size, err := a.openBlob(entry.Digest)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if size != entry.Size {
		return errBundle
	}
	hash := sha256.New()
	if metadata == nil {
		if bytes, err := io.Copy(hash, f); err != nil || bytes != size {
			return errBundle
		}
	} else if err := readJSON(io.TeeReader(f, hash), maxMetadata, metadata); err != nil {
		return err
	}
	if "sha256:"+hex.EncodeToString(hash.Sum(nil)) != entry.Digest {
		return errBundle
	}
	return nil
}

func (a *archive) remember(entry descriptor) (bool, error) {
	if entry.MediaType == "" || len(entry.URLs) != 0 || len(entry.Data) != 0 || entry.Size <= 0 {
		return false, errBundle
	}
	if old, ok := a.entries[entry.Digest]; ok {
		if old.Size != entry.Size || old.MediaType != entry.MediaType {
			return false, errBundle
		}
		return true, nil
	}
	if len(a.entries) >= maxBlobs {
		return false, errBundle
	}
	a.entries[entry.Digest] = entry
	return false, nil
}

func (a *archive) visitIndex(children []descriptor, depth int) error {
	members := make(map[string]descriptor, len(children))
	for _, child := range children {
		if err := a.visit(child, depth+1); err != nil {
			return err
		}
		if actual, ok := a.platforms[child.Digest]; ok && child.Platform != nil && actual != *child.Platform {
			return errBundle
		}
		members[child.Digest] = child
	}
	for _, child := range children {
		subject, isAttestation := a.attestations[child.Digest]
		if !isAttestation {
			continue
		}
		sibling, exists := members[subject.Digest]
		actual, isImage := a.platforms[subject.Digest]
		if child.Platform == nil || *child.Platform != (platform{OS: "unknown", Architecture: "unknown"}) ||
			child.Annotations["vnd.docker.reference.type"] != "attestation-manifest" ||
			child.Annotations["vnd.docker.reference.digest"] != subject.Digest ||
			!exists || !isImage || actual.OS == "unknown" || actual.Architecture == "unknown" ||
			sibling.MediaType != subject.MediaType || sibling.Size != subject.Size {
			return errBundle
		}
	}
	return nil
}

func (a *archive) visitAttestation(entry descriptor, doc imageDocument) error {
	config := *doc.Config
	// BuildKit embeds the canonical empty config in new OCI attestations. Keep
	// and verify its catalogued blob just as for every other archive member.
	if entry.MediaType != ociManifest || doc.Subject == nil || len(doc.Layers) == 0 ||
		config.MediaType != ociEmpty || config.Size != 2 || config.Digest != "sha256:"+digestBytes([]byte("{}")) ||
		len(config.Data) != 0 && string(config.Data) != "{}" {
		return errBundle
	}
	config.Data = nil
	known, err := a.remember(config)
	if err != nil {
		return err
	}
	if !known {
		if err := a.verifyBlob(config, nil); err != nil {
			return err
		}
	}
	a.attestations[entry.Digest] = *doc.Subject
	return nil
}

func (a *archive) visitImageConfig(digest string, config descriptor) error {
	if config.MediaType != "application/vnd.oci.image.config.v1+json" &&
		config.MediaType != "application/vnd.docker.container.image.v1+json" {
		return errBundle
	}
	// Different manifests can share an image config. Decode it for each
	// manifest so each platform assignment is always derived from its config.
	if _, err := a.remember(config); err != nil {
		return err
	}
	var actual platform
	if err := a.verifyBlob(config, &actual); err != nil {
		return err
	}
	if actual.OS == "" || actual.Architecture == "" {
		return errBundle
	}
	a.platforms[digest] = actual
	return nil
}

func (a *archive) visit(entry descriptor, depth int) error {
	if depth > maxDepth {
		return errBundle
	}
	known, err := a.remember(entry)
	if err != nil || known {
		return err
	}
	var doc imageDocument
	if err := a.verifyBlob(entry, &doc); err != nil {
		return err
	}
	if doc.MediaType != entry.MediaType || doc.SchemaVersion != 2 {
		return errBundle
	}
	if doc.Subject != nil && (len(doc.Subject.URLs) != 0 || len(doc.Subject.Data) != 0 || !a.admitted[doc.Subject.Digest]) {
		return errBundle
	}
	switch doc.MediaType {
	case ociIndex, dockerIndex:
		if len(doc.Manifests) == 0 || doc.Config != nil || len(doc.Layers) != 0 {
			return errBundle
		}
		return a.visitIndex(doc.Manifests, depth)
	case ociManifest, dockerManifest:
		if doc.Config == nil || len(doc.Manifests) != 0 {
			return errBundle
		}
		if doc.ArtifactType == attestation {
			if err := a.visitAttestation(entry, doc); err != nil {
				return err
			}
		} else if err := a.visitImageConfig(entry.Digest, *doc.Config); err != nil {
			return err
		}
		for _, layer := range doc.Layers {
			if doc.ArtifactType == attestation && layer.MediaType != inToto {
				return errBundle
			}
			switch layer.MediaType {
			case ociIndex, dockerIndex, ociManifest, dockerManifest:
				return errBundle
			}
			known, err := a.remember(layer)
			if err != nil {
				return err
			}
			if !known {
				if err := a.verifyBlob(layer, nil); err != nil {
					return err
				}
			}
		}
	default:
		return errBundle
	}
	return nil
}

func tarMember(t *tar.Writer, name string, body []byte) error {
	if err := t.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err := t.Write(body)
	return err
}

func (a *archive) writeTo(output io.Writer) error {
	t := tar.NewWriter(output)
	layout := []byte(`{"imageLayoutVersion":"1.0.0"}`)
	if err := tarMember(t, "oci-layout", layout); err != nil {
		return err
	}
	entry := a.root
	// containerd resolves the full digest-qualified name from this annotation.
	entry.Annotations = map[string]string{"io.containerd.image.name": a.ref}
	index, err := json.Marshal(imageDocument{SchemaVersion: 2, MediaType: ociIndex, Manifests: []descriptor{entry}})
	if err != nil {
		return err
	}
	if err := tarMember(t, "index.json", index); err != nil {
		return err
	}
	digests := make([]string, 0, len(a.entries))
	for digest := range a.entries {
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	for _, digest := range digests {
		f, size, err := a.openBlob(digest)
		if err != nil {
			return err
		}
		if size != a.entries[digest].Size {
			_ = f.Close()
			return errBundle
		}
		path := "blobs/sha256/" + strings.TrimPrefix(digest, "sha256:")
		err = t.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: size, Typeflag: tar.TypeReg})
		if err == nil {
			hash := sha256.New()
			_, err = io.CopyN(io.MultiWriter(t, hash), f, size)
			if err == nil && "sha256:"+hex.EncodeToString(hash.Sum(nil)) != digest {
				err = fmt.Errorf("%w: blob changed during transfer", errBundle)
			}
		}
		_ = f.Close()
		if err != nil {
			return err
		}
	}
	return t.Close()
}
