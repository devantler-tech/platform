// Package passwordhashes_test refuses a password hash committed to this repository.
//
// A password hash is not a plaintext secret, but anyone who can read the repository can
// guess against it offline. Betterleaks (MegaLinter) treats hash shapes as non-secret by
// design, so nothing else stops one: password verifiers belong in OpenBao, delivered
// through an ExternalSecret, like every other credential here.
package passwordhashes_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The crypt(3)-style verifiers: bcrypt, argon2, SHA-crypt and MD5-crypt (htpasswd apr1).
var passwordHash = regexp.MustCompile(
	`\$2[abxy]?\$[0-9]{2}\$[./0-9A-Za-z]{53}` +
		`|\$argon2(?:id|i|d)\$v=[0-9]+\$m=[0-9]+,t=[0-9]+,p=[0-9]+\$[0-9A-Za-z+/]+\$[0-9A-Za-z+/]+` +
		`|\$[56]\$(?:rounds=[0-9]+\$)?[./0-9A-Za-z]{1,16}\$[./0-9A-Za-z]{43,86}` +
		`|\$(?:1|apr1)\$[./0-9A-Za-z]{1,8}\$[./0-9A-Za-z]{22}`,
)

// Fixtures are assembled at run time, so this file never holds a hash itself.
func fixture(prefix string, n int) string {
	return prefix + strings.Repeat("a", n)
}

func TestFindsPasswordHashes(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"bcrypt 2y":   fixture("$2y$10$", 53),
		"bcrypt 2a":   fixture("$2a$12$", 53),
		"bcrypt 2b":   fixture("$2b$05$", 53),
		"argon2id":    "$argon2id$v=19$m=65536,t=3,p=4$" + fixture("c2FsdA$", 43),
		"sha512crypt": fixture("$6$saltsalt$", 86),
		"sha256crypt": fixture("$5$rounds=5000$salt$", 43),
		"apr1":        fixture("$apr1$salt$", 22),
		"md5crypt":    fixture("$1$saltsalt$", 22),
	}

	for name, hash := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			for _, line := range []string{
				"hash: " + hash + "\n",
				`passwordHash: "` + hash + `"`,
				"admin:" + hash,
			} {
				if got := findHashes([]byte(line)); len(got) != 1 || got[0] != hash {
					t.Errorf("found %q in %q, want %q", got, line, hash)
				}
			}
		})
	}
}

func TestIgnoresOtherText(t *testing.T) {
	t.Parallel()

	for _, text := range []string{
		`echo "$1$2"`,
		`value: "${PASSWORD}"`,
		"password: '{{ .password | bcrypt }}'",
		fixture("$2y$10$", 52),
		fixture("$1$saltsalt$", 21),
		"sha256:" + strings.Repeat("0", 64),
	} {
		if got := findHashes([]byte(text)); len(got) != 0 {
			t.Errorf("found %q in %q", got, text)
		}
	}
}

func TestRepositoryHoldsNoPasswordHash(t *testing.T) {
	t.Parallel()

	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root

	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("listing tracked files: %v", err)
	}

	files := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(files) < 100 {
		t.Fatalf("listed only %d tracked files under %s", len(files), root)
	}

	for _, name := range files {
		info, statErr := os.Lstat(filepath.Join(root, name))
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}

		content, readErr := os.ReadFile(filepath.Join(root, name))
		if readErr != nil {
			t.Errorf("reading %s: %v", name, readErr)

			continue
		}

		if bytes.IndexByte(content, 0) >= 0 {
			continue
		}

		if found := findHashes(content); len(found) > 0 {
			t.Errorf("%s holds %d password hash(es); keep password verifiers in OpenBao and deliver them with an ExternalSecret",
				name, len(found))
		}
	}

	t.Logf("checked %d tracked files", len(files))
}

// findHashes returns each password hash in content.
func findHashes(content []byte) []string {
	var found []string
	for _, match := range passwordHash.FindAll(content, -1) {
		found = append(found, string(match))
	}

	return found
}
