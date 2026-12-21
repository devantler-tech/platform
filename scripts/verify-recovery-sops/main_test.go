package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const prodDocument = "k8s/clusters/prod/bootstrap/demo.enc.yaml"

func sourceArchive(t *testing.T, name string, data []byte) ([]byte, string) {
	t.Helper()
	var contents bytes.Buffer
	archive := tar.NewWriter(&contents)
	if err := archive.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0600, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(contents.Bytes())
	return contents.Bytes(), hex.EncodeToString(sum[:])
}

func TestSourceProofAcceptsOnlyAnAdmittedProductionAgeArchive(t *testing.T) {
	ageOnly := "sops:\n  age:\n    - recipient: age1pq1" + strings.Repeat("a", 1952) +
		"\n      enc: '-----BEGIN AGE ENCRYPTED FILE-----'\n  mac: encrypted\n  version: 3.13.3\n"
	for _, tc := range []struct {
		name, file, metadata string
		wrongHash, pass      bool
	}{
		{"production archive", prodDocument, ageOnly, false, true},
		{"unbound archive", prodDocument, ageOnly, true, false},
		{"local only", "k8s/clusters/local/bootstrap/demo.enc.yaml", ageOnly, false, false},
		{"traversal", "k8s/elsewhere/../clusters/prod/bootstrap/demo.enc.yaml", ageOnly, false, false},
		{"cloud fallback", prodDocument, ageOnly + "  kms: [{arn: fixture}]\n", false, false},
		{"mixed document", prodDocument, ageOnly + "---\na: other\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, hash := sourceArchive(t, tc.file, []byte(tc.metadata))
			if tc.wrongHash {
				hash = strings.Repeat("0", 64)
			}
			_, err := readSource(bytes.NewReader(data), hash)
			if (err == nil) != tc.pass {
				t.Fatalf("unexpected archive validation: %v", err)
			}
		})
	}
}

func TestNativeSOPSProofWithPostQuantumIdentity(t *testing.T) {
	sops, sopsErr := exec.LookPath("sops")
	age, ageErr := exec.LookPath("age-keygen")
	if sopsErr != nil || ageErr != nil {
		t.Skip("native SOPS and age-keygen are required for the synthetic test")
	}
	work := t.TempDir()
	identity := filepath.Join(work, "identity")
	if err := exec.Command(age, "-pq", "-o", identity).Run(); err != nil {
		t.Fatal("synthetic post-quantum key generation failed")
	}
	recipient, err := exec.Command(age, "-y", identity).Output()
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(recipient)), "age1pq1") {
		t.Fatal("synthetic recipient generation failed")
	}
	encrypt := exec.Command(sops, "encrypt", "--input-type", "yaml", "--output-type", "yaml",
		"--encrypted-regex", "^data$", "--age", strings.TrimSpace(string(recipient)), "/dev/stdin")
	encrypt.Dir = work
	encrypt.Stdin = strings.NewReader("kind: Secret\nmetadata:\n  name: synthetic\n" +
		"data:\n  probe: YXJ0aWZpY2lhbA==\n")
	encrypted, err := encrypt.Output()
	if err != nil {
		t.Fatal("native fixture encryption failed")
	}
	archive := filepath.Join(work, "source.tar")
	prove := func(data []byte) error {
		source, digest := sourceArchive(t, prodDocument, data)
		if err := os.WriteFile(archive, source, 0600); err != nil {
			t.Fatal(err)
		}
		return proveSource(t.Context(), archive, digest, sops, identity)
	}
	if err := prove(encrypted); err != nil {
		t.Fatal("native SOPS refused the synthetic archive")
	}
	tampered := bytes.Replace(encrypted, []byte("name: synthetic"), []byte("name: replaced"), 1)
	if bytes.Equal(tampered, encrypted) || prove(tampered) == nil {
		t.Fatal("native SOPS accepted tampered YAML or the fixture did not alter it")
	}
}
