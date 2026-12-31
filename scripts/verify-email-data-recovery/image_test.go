package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const fixtureImage = "ghcr.io/devantler-tech/platform-private-mail-bootstrap@sha256:1111111111111111111111111111111111111111111111111111111111111111"

const fixtureV1Image = "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@sha256:1111111111111111111111111111111111111111111111111111111111111111"

// publisherFixture is the publisher's matrix, with the 1.x rows of its two jobs.
func publisherFixture(verify, publish string) string {
	job := func(rows string) string { return "{strategy: {matrix: {include: [" + rows + "]}}}" }
	return "jobs: {verify: " + job(verify) + ", publish: " + job(publish) + "}\n"
}

const (
	publisherV1Row        = `{server: "` + recoveryV1Server + `", image: "` + recoveryV1Repository + `"}`
	publisherRehearsalRow = `{server: "` + rehearsalV1Server + `", image: "` + recoveryV1Repository + `"}`
	publisherOldRow       = `{server: "v0.16.27@sha256:c4", image: "` + recoveryRuntimeRepository + `"}`
)

func TestImageFactUsesTheDeclaredDigestAndCompatibleBinaryBase(t *testing.T) {
	declaration := `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
images:
  - name: ghcr.io/devantler-tech/platform-private-mail-bootstrap
    digest: sha256:1111111111111111111111111111111111111111111111111111111111111111
`
	dockerfile := "FROM other.example/build:1 AS build\nFROM " + recoveryBaseImage + "\nUSER 2000:2000\n"
	image, err := declaredRecoveryImage(strings.NewReader(declaration), strings.NewReader(dockerfile), strings.NewReader(""))
	if err != nil || image != fixtureImage {
		t.Fatal("reviewed runtime digest and compatible binary base were refused")
	}
	for name, input := range map[string]string{
		"unpinned":        strings.ReplaceAll(declaration, "sha256:1111111111111111111111111111111111111111111111111111111111111111", "latest"),
		"foreign-image":   strings.ReplaceAll(declaration, "ghcr.io/devantler-tech/platform-private-mail-bootstrap", "other.example/foreign"),
		"duplicate":       declaration + "  - name: ghcr.io/devantler-tech/platform-private-mail-bootstrap\n    digest: sha256:2222222222222222222222222222222222222222222222222222222222222222\n",
		"second-document": declaration + "---\nkind: Kustomization\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := declaredRecoveryImage(strings.NewReader(input), strings.NewReader(dockerfile), strings.NewReader("")); err == nil {
				t.Fatal("ambiguous or unreviewed image fact was accepted")
			}
		})
	}
	if _, err := declaredRecoveryImage(strings.NewReader(declaration), strings.NewReader("FROM other.example/incompatible:1\n"), strings.NewReader(publisherFixture(publisherV1Row, publisherV1Row))); err == nil {
		t.Fatal("an incompatible datastore reader was accepted")
	}
}

// The declaration selects the 1.x image by its new name, and its publisher names the
// server in it. The default recipe, which is 0.16.27's, says nothing about it.
func TestImageFactAcceptsTheV1ImageOfTheProvenServer(t *testing.T) {
	declaration := func(newName string) string {
		return "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nimages:\n  - name: " + recoveryRuntimeRepository +
			"\n    newName: " + newName + "\n    digest: sha256:1111111111111111111111111111111111111111111111111111111111111111\n"
	}
	both := publisherOldRow + ", " + publisherV1Row
	read := func(declaration, publisher string) (string, error) {
		return declaredRecoveryImage(strings.NewReader(declaration), strings.NewReader("FROM "+recoveryBaseImage+"\n"), strings.NewReader(publisher))
	}
	image, err := read(declaration(recoveryV1Repository), publisherFixture(both, both))
	if err != nil || image != fixtureV1Image || !storeV1(image) || storeV1(fixtureImage) {
		t.Fatal("the reviewed 1.x image was refused or taken for the other generation")
	}
	withRehearsal := both + ", " + publisherRehearsalRow
	if _, err := read(declaration(recoveryV1Repository), publisherFixture(withRehearsal, withRehearsal)); err != nil {
		t.Fatal("the current recovery image must coexist with the historical rehearsal image")
	}
	for _, newName := range []string{recoveryV1Repository + "-other", "other.example/foreign", recoveryRuntimeRepository + "/candidate"} {
		if _, err := read(declaration(newName), publisherFixture(both, both)); err == nil {
			t.Fatalf("the image %s was accepted", newName)
		}
	}
	other := strings.Replace(both, "v1.3.2@", "v1.3.3@", 1)
	wrongDigest := strings.Replace(both, recoveryV1Server, "v1.3.2@sha256:"+strings.Repeat("1", 64), 1)
	for name, publisher := range map[string]string{
		"another server":             publisherFixture(other, both),
		"another published server":   publisherFixture(both, other),
		"another digest":             publisherFixture(both, wrongDigest),
		"historical candidate only":  publisherFixture(publisherRehearsalRow, publisherRehearsalRow),
		"unpublished":                publisherFixture(both, publisherOldRow),
		"unverified":                 publisherFixture(publisherOldRow, both),
		"duplicate":                  publisherFixture(both, both+", "+publisherV1Row),
		"unreadable":                 "jobs: [",
		"empty":                      "",
		"unmatched image repository": publisherFixture(both, strings.Replace(both, recoveryV1Repository, recoveryV1Repository+"2", 1)),
	} {
		if _, err := read(declaration(recoveryV1Repository), publisher); err == nil {
			t.Errorf("a publisher with %s row was accepted", name)
		}
	}
	// The repository's own publisher builds the proven server.
	publisher, err := os.Open("../../.github/workflows/publish-private-mail-bootstrap.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = publisher.Close() }()
	if publishedV1Server(publisher, recoveryV1Server) != nil {
		t.Fatal("the publisher builds the 1.x image from a server that is not proved here")
	}
}

func TestHistoricalCandidatePinIsIndependentOfTheServingRuntime(t *testing.T) {
	t.Chdir(t.TempDir())
	const publisher = ".github/workflows/publish-private-mail-bootstrap.yaml"
	if err := os.MkdirAll(filepath.Dir(publisher), 0700); err != nil {
		t.Fatal(err)
	}
	writePublisher := func(row string) {
		t.Helper()
		if err := os.WriteFile(publisher, []byte(publisherFixture(row, row)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writePublisher(publisherRehearsalRow)
	if publishedCandidate() != nil {
		t.Fatal("the reviewed legacy-to-1.x rehearsal image must remain valid")
	}
	writePublisher(publisherV1Row)
	if publishedCandidate() == nil {
		t.Fatal("the current recovery image cannot stand in for the historical rehearsal pin")
	}
}

// Each image's reader opens only a store of its own generation.
func TestReaderOpensOnlyAStoreOfItsOwnGeneration(t *testing.T) {
	for _, tc := range []struct {
		name, marker  string
		link, old, v1 bool
	}{
		{name: "no marker", old: true},
		{name: "a marker of 1.x", marker: "1\n", v1: true},
		{name: "an unfinished migration", marker: "migrating\n"},
		{name: "an unknown marker", marker: "2\n"},
		{name: "a linked marker", marker: "1\n", link: true},
		{name: "a dangling marker", link: true},
	} {
		for image, opens := range map[string]bool{fixtureImage: tc.old, fixtureV1Image: tc.v1} {
			dir := t.TempDir()
			marker := filepath.Join(dir, ".private-mail-store-generation")
			file := marker
			if tc.link {
				file = filepath.Join(dir, "elsewhere")
				if err := os.Symlink(file, marker); err != nil {
					t.Fatal(err)
				}
			}
			if tc.marker != "" {
				if err := os.WriteFile(file, []byte(tc.marker), 0600); err != nil {
					t.Fatal(err)
				}
			}
			reader := items(child(recoveryReader(invocation{}, image), "spec"), "containers")[0]
			command := reader["command"].([]any)
			script := strings.ReplaceAll(command[2].(string), "/var/lib/stalwart", dir)
			if !strings.HasSuffix(script, "\nexec /usr/local/bin/stalwart --config /etc/stalwart/config.json\n") || reader["args"] != nil {
				t.Fatal("the reader does not end as the server")
			}
			script = strings.Replace(script, "exec /usr/local/bin/stalwart", "echo opened", 1)
			output, _ := exec.Command(command[0].(string), command[1].(string), script).Output()
			if strings.HasPrefix(string(output), "opened") != opens {
				t.Errorf("%s: %s opened the store = %v, want %v", tc.name, image, !opens, opens)
			}
		}
	}
}

func TestCurrentProductionDeclarationProvidesOneCompatibleRecoveryImage(t *testing.T) {
	t.Chdir("../..")
	image, err := loadRecoveryImage()
	if err != nil || !regexp.MustCompile(`^ghcr\.io/devantler-tech/platform-private-mail-bootstrap(-candidate)?@sha256:[0-9a-f]{64}$`).MatchString(image) {
		t.Fatal("current production declarations do not provide a compatible fixed reader")
	}
}
