// verify-recovery-sops authenticates the production manifests in the admitted
// source archive with the recovered Age identity. Native SOPS discards plaintext.
package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

const maxDocument = 2 << 20

var (
	digestPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	classicAge       = regexp.MustCompile(`^age1[023456789ac-hj-np-z]{58}$`)
	hybridAge        = regexp.MustCompile(`^age1pq1[023456789ac-hj-np-z]+$`)
	errInvalidSource = errors.New("invalid or unverifiable source")
)

func main() {
	if len(os.Args) == 4 && os.Args[1] == "--check" {
		if _, err := sourceDocuments(os.Args[2], os.Args[3]); err == nil {
			fmt.Println("RECOVERY_SOPS=MEDIA_VERIFIED")
			return
		}
	}
	if len(os.Args) == 5 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := proveSource(ctx, os.Args[1], os.Args[2], os.Args[3], os.Args[4]); err == nil {
			fmt.Println("RECOVERY_SOPS=SOURCE_VERIFIED")
			return
		}
	}
	fmt.Fprintln(os.Stderr, "RECOVERY_SOPS=REFUSED")
	os.Exit(1)
}

func proveSource(ctx context.Context, archive, expected, sops, identity string) error {
	if !filepath.IsAbs(sops) || !filepath.IsAbs(identity) {
		return errInvalidSource
	}
	info, err := os.Lstat(identity)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() < 1 || info.Size() > 4096 {
		return errInvalidSource
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return errInvalidSource
	}
	docs, err := sourceDocuments(archive, expected)
	if err != nil {
		return err
	}
	for _, doc := range docs {
		run := exec.CommandContext(ctx, sops, "decrypt", "--input-type", "yaml", "--output-type", "yaml", "/dev/stdin")
		run.Dir = filepath.Dir(identity)
		run.Env = []string{"PATH=/nonexistent", "LC_ALL=C", "HOME=" + run.Dir, "SOPS_AGE_KEY_FILE=" + identity}
		run.Stdin = bytes.NewReader(doc)
		// Native SOPS checks the encrypted document's MAC. Its output and
		// diagnostics may contain recovered data and remain discarded.
		if err := run.Run(); err != nil {
			return errInvalidSource
		}
	}
	return nil
}

func sourceDocuments(archive, expected string) ([][]byte, error) {
	if !filepath.IsAbs(archive) || !digestPattern.MatchString(expected) {
		return nil, errInvalidSource
	}
	info, err := os.Lstat(archive)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errInvalidSource
	}
	file, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return readSource(file, expected)
}

func readSource(input io.Reader, expected string) ([][]byte, error) {
	hash := sha256.New()
	stream := io.TeeReader(input, hash)
	archive := tar.NewReader(stream)
	var docs [][]byte
	seen := map[string]bool{}
	total := int64(0)
	hasProdBootstrap := false
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		name := path.Clean(header.Name)
		if !strings.HasPrefix(name, "k8s/") || strings.HasPrefix(name, "k8s/clusters/local/") ||
			(!strings.HasSuffix(name, ".enc.yaml") && !strings.HasSuffix(name, ".enc.yml")) {
			continue
		}
		if header.Typeflag != tar.TypeReg || header.Name != name || seen[name] ||
			header.Size < 1 || header.Size > maxDocument || total+header.Size > 32*maxDocument {
			return nil, errInvalidSource
		}
		seen[name] = true
		total += header.Size
		data, err := io.ReadAll(archive)
		if err != nil || !ageOnlyDocuments(data) {
			return nil, errInvalidSource
		}
		hasProdBootstrap = hasProdBootstrap || strings.HasPrefix(name, "k8s/clusters/prod/bootstrap/")
		docs = append(docs, data)
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return nil, err
	}
	if !hasProdBootstrap || hex.EncodeToString(hash.Sum(nil)) != expected {
		return nil, errInvalidSource
	}
	return docs, nil
}

func ageOnlyDocuments(data []byte) bool {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	found := false
	for {
		var document map[string]yaml.Node
		if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
			return found
		} else if err != nil {
			return false
		}
		meta, ok := document["sops"]
		if !ok || meta.Kind != yaml.MappingNode || !ageOnlyMetadata(&meta) {
			return false
		}
		found = true
	}
}

func ageOnlyMetadata(meta *yaml.Node) bool {
	var recipients yaml.Node
	seen := map[string]bool{}
	for i := 0; i < len(meta.Content); i += 2 {
		key, value := meta.Content[i], meta.Content[i+1]
		if key.Tag != "!!str" || seen[key.Value] {
			return false
		}
		seen[key.Value] = true
		switch key.Value {
		case "age":
			recipients = *value
		case "encrypted_regex", "unencrypted_regex", "encrypted_suffix", "unencrypted_suffix",
			"encrypted_comment_regex", "unencrypted_comment_regex", "mac_only_encrypted", "lastmodified", "mac", "version":
			if value.Kind != yaml.ScalarNode {
				return false
			}
		default:
			// Cloud providers, plugins and key groups are outside the
			// repository's age-only, offline recovery custody.
			return false
		}
	}
	if !seen["mac"] || recipients.Kind != yaml.SequenceNode || len(recipients.Content) == 0 {
		return false
	}
	for _, entry := range recipients.Content {
		if entry.Kind != yaml.MappingNode || len(entry.Content) != 4 {
			return false
		}
		ageFields := map[string]string{}
		for i := 0; i < len(entry.Content); i += 2 {
			key, value := entry.Content[i], entry.Content[i+1]
			if key.Tag != "!!str" || value.Tag != "!!str" || value.Kind != yaml.ScalarNode {
				return false
			}
			ageFields[key.Value] = value.Value
		}
		recipient := ageFields["recipient"]
		isClassic := classicAge.MatchString(recipient)
		isHybrid := len(recipient) == 1959 && hybridAge.MatchString(recipient)
		if (!isClassic && !isHybrid) ||
			!strings.HasPrefix(ageFields["enc"], "-----BEGIN AGE ENCRYPTED FILE-----") {
			return false
		}
	}
	return true
}
