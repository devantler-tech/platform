package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSnapshotRootSelectsExactCompleteManifest(t *testing.T) {
	t.Parallel()

	const wanted = "0123456789abcdef0123456789abcdef"
	const other = "fedcba9876543210fedcba9876543210"
	const object = "k0123456789abcdef0123456789abcdef"
	const latest = "kfedcba9876543210fedcba9876543210"
	first := `{"id":"` + wanted + `","rootEntry":{"type":"d","obj":"` + object + `"}}`
	second := `{"id":"` + other + `","rootEntry":{"type":"d","obj":"` + latest + `"}}`
	list := []byte("[" + second + "," + first + "]")
	if got, err := snapshotRoot(list, wanted); err != nil || got != object {
		t.Fatal("wanted manifest did not resolve to its own root")
	}
	for _, invalid := range []string{
		"[" + second + "]",
		"[" + first + "," + first + "]",
		strings.ReplaceAll("["+first+"]", `"rootEntry"`, `"incomplete":"interrupted","rootEntry"`),
		strings.ReplaceAll("["+first+"]", object, "../outside"),
		strings.ReplaceAll("["+first+"]", `"type":"d"`, `"type":"s"`),
	} {
		if got, err := snapshotRoot([]byte(invalid), wanted); err == nil || got != "" {
			t.Fatal("unsafe or unavailable manifest resolved to a root")
		}
	}
}

func TestSnapshotListingLimitAppliesToStreamedOutput(t *testing.T) {
	t.Parallel()

	list := &boundedBuffer{max: 4}
	input := struct{ io.Reader }{Reader: strings.NewReader("more than four bytes")}
	if _, err := io.Copy(list, input); err == nil || len(list.Bytes()) > 4 {
		t.Fatal("repository output exceeded its memory limit")
	}
}

func TestExtractRepositoryBindsArchiveAndRefusesUnsafeEntries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		headers []tar.Header
		change  bool
		ok      bool
	}{
		{name: "repository", ok: true, headers: []tar.Header{
			{Name: "./", Mode: 0700, Typeflag: tar.TypeDir},
			{Name: "./packs/chunk", Mode: 0600, Typeflag: tar.TypeReg, Size: 1},
		}},
		{name: "tampered", change: true, headers: []tar.Header{{Name: "chunk", Mode: 0600, Typeflag: tar.TypeReg, Size: 1}}},
		{name: "parent", headers: []tar.Header{{Name: "../outside", Mode: 0600, Typeflag: tar.TypeReg, Size: 1}}},
		{name: "absolute", headers: []tar.Header{{Name: "/outside", Mode: 0600, Typeflag: tar.TypeReg, Size: 1}}},
		{name: "symlink", headers: []tar.Header{{Name: "alias", Mode: 0700, Typeflag: tar.TypeSymlink, Linkname: "../outside"}}},
		{name: "hardlink", headers: []tar.Header{{Name: "alias", Mode: 0600, Typeflag: tar.TypeLink, Linkname: "../outside"}}},
		{name: "duplicate", headers: []tar.Header{
			{Name: "chunk", Mode: 0600, Typeflag: tar.TypeReg, Size: 1},
			{Name: "chunk", Mode: 0600, Typeflag: tar.TypeReg, Size: 1},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			parent := t.TempDir()
			destination := filepath.Join(parent, "repository")
			if err := os.Mkdir(destination, 0700); err != nil {
				t.Fatal(err)
			}
			var data bytes.Buffer
			tw := tar.NewWriter(&data)
			for _, entry := range test.headers {
				if err := tw.WriteHeader(&entry); err != nil {
					t.Fatal(err)
				}
				if entry.Size > 0 {
					if _, err := tw.Write([]byte("x")); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(data.Bytes())
			if test.change {
				data.WriteString("trailing bytes change the committed archive")
			}
			archive := filepath.Join(parent, "archive.tar")
			if err := os.WriteFile(archive, data.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			if err := extractRepository(archive, destination, hex.EncodeToString(digest[:])); (err == nil) != test.ok {
				t.Fatalf("unexpected archive result: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(parent, "outside")); !os.IsNotExist(err) {
				t.Fatal("archive escaped the recovery repository")
			}
		})
	}
}
