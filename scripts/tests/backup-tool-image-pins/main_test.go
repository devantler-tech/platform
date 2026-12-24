// Package backuptoolimagepins keeps the copies of the backup tool images in the recovery scripts
// and workflows equal to the OpenBao backup manifest, and readable by Renovate (#8242).
package backuptoolimagepins

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const backupManifest = "k8s/bases/infrastructure/openbao/backup/cron-job.yaml"

// A second busybox build is used elsewhere, so only the musl tag the backup uses is a copy of it.
var toolImage = regexp.MustCompile(`(?:docker\.io/library/busybox:[^@\s]+-musl|quay\.io/minio/aistor/mc:[^@\s]+)@sha256:[a-f0-9]{64}`)

type manager struct {
	CustomType          string   `json:"customType"`
	ManagerFilePatterns []string `json:"managerFilePatterns"`
	MatchStrings        []string `json:"matchStrings"`
	DatasourceTemplate  string   `json:"datasourceTemplate"`
}

func read(t *testing.T, root, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, path))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func patterns(t *testing.T, path string, managers []manager) []*regexp.Regexp {
	t.Helper()
	var found []*regexp.Regexp
	for _, candidate := range managers {
		if candidate.CustomType != "regex" || candidate.DatasourceTemplate != "docker" {
			continue
		}
		if !slices.ContainsFunc(candidate.ManagerFilePatterns, func(pattern string) bool {
			return regexp.MustCompile(strings.Trim(pattern, "/")).MatchString(path)
		}) {
			continue
		}
		for _, match := range candidate.MatchStrings {
			found = append(found, regexp.MustCompile(match))
		}
	}
	return found
}

// tracked reports whether Renovate reads the whole pin as one image, tag and digest.
func tracked(image, content string, matchers []*regexp.Regexp) bool {
	return slices.ContainsFunc(matchers, func(matcher *regexp.Regexp) bool {
		name, value, digest := matcher.SubexpIndex("depName"), matcher.SubexpIndex("currentValue"), matcher.SubexpIndex("currentDigest")
		if name < 0 || value < 0 || digest < 0 {
			return false
		}
		return slices.ContainsFunc(matcher.FindAllStringSubmatch(content, -1), func(groups []string) bool {
			return groups[name]+":"+groups[value]+"@"+groups[digest] == image
		})
	})
}

func TestBackupToolImageCopiesMoveWithTheManifest(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the repository")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "../../.."))
	want := toolImage.FindAllString(read(t, root, backupManifest), -1)
	if len(want) != 2 {
		t.Fatalf("%s must pin one busybox and one mc image, found %v", backupManifest, want)
	}
	var config struct {
		CustomManagers []manager `json:"customManagers"`
	}
	if err := json.Unmarshal([]byte(read(t, root, ".github/renovate.json")), &config); err != nil {
		t.Fatal(err)
	}

	copies := 0
	for _, tree := range []string{"scripts", ".github"} {
		err := filepath.WalkDir(filepath.Join(root, tree), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			content := read(t, root, relative)
			for _, image := range toolImage.FindAllString(content, -1) {
				copies++
				if !slices.Contains(want, image) {
					t.Errorf("%s pins %s, but the backup manifest does not", relative, image)
				}
				if !tracked(image, content, patterns(t, relative, config.CustomManagers)) {
					t.Errorf("Renovate does not read %s in %s: list the file in .github/renovate.json", image, relative)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if copies == 0 {
		t.Fatal("found no copy of the backup tool images: the scan is broken")
	}
}
