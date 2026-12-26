// Package projects checks that nobody can forget a hosted project in the lists
// that a restore reads.
//
// A project keeps its database and its claims in its own repository, so they are
// not rendered here. What this repository does see is the project's folder and the
// ObjectStore its database backs up to. Each folder needs a decision about files,
// and each ObjectStore needs a database that the restore knows.
//
// It cannot see a database without an ObjectStore, or two databases that share one.
// The comparison at the end of a restore reports their volumes.
package projects

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const root = "../.."

type object struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"metadata"`
	Spec yaml.Node `yaml:"spec"`
}

func (o object) id() string { return o.Metadata.Namespace + "/" + o.Metadata.Name }

func (o object) is(group, kind string) bool {
	return o.Kind == kind && strings.HasPrefix(o.APIVersion, group+"/")
}

type withoutFiles struct {
	Project string `yaml:"project"`
	Reason  string `yaml:"reason"`
}

// lists is what the restore and this test read about the projects.
type lists struct {
	claims       []string // Restored claims, as namespace/name.
	databases    []string // Databases that start from their archive, as namespace/name.
	withoutFiles []withoutFiles
}

func parse(data []byte) ([]object, error) {
	var objects []object
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var next object
		err := decoder.Decode(&next)
		if errors.Is(err, io.EOF) {
			return objects, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read rendered manifests: %w", err)
		}
		objects = append(objects, next)
	}
}

func render(t *testing.T, path string) []object {
	t.Helper()
	command := exec.CommandContext(t.Context(), "kubectl", "kustomize", filepath.Join(root, "k8s", path))
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("render %s: %v\n%s", path, err, stderr.String())
	}
	objects, err := parse(output)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return objects
}

// production returns every object in the folders of the stages that Flux applies.
func production(t *testing.T) []object {
	t.Helper()
	var all []object
	for _, stage := range render(t, "clusters/prod") {
		if !stage.is("kustomize.toolkit.fluxcd.io", "Kustomization") {
			continue
		}
		var spec struct {
			Path string `yaml:"path"`
		}
		if err := stage.Spec.Decode(&spec); err != nil || spec.Path == "" {
			t.Fatalf("stage %s has no path: %v", stage.id(), err)
		}
		all = append(all, render(t, spec.Path)...)
	}
	return all
}

// folders returns the name of every hosted project's folder.
func folders(t *testing.T) []string {
	t.Helper()
	var projects []string
	for _, layer := range []string{"bases", "providers/hetzner"} {
		entries, err := os.ReadDir(filepath.Join(root, "k8s", layer, "apps/tenants"))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				projects = append(projects, entry.Name())
			}
		}
	}
	slices.Sort(projects)
	return slices.Compact(projects)
}

func read(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(into); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func readLists(t *testing.T) lists {
	t.Helper()
	var known lists
	groups := map[string][]string{}
	read(t, filepath.Join(root, "scripts/restored-volumes.yaml"), &groups)
	for _, claims := range groups {
		known.claims = append(known.claims, claims...)
	}
	databases := map[string]map[string]string{}
	read(t, filepath.Join(root, "scripts/restored-databases.yaml"), &databases)
	for database := range databases {
		known.databases = append(known.databases, database)
	}
	read(t, "projects-without-files.yaml", &known.withoutFiles)
	return known
}

// problems returns one line per project or ObjectStore that the lists miss.
func problems(projects []string, objects []object, known lists) []string {
	var found []string
	report := func(format string, values ...any) { found = append(found, fmt.Sprintf(format, values...)) }

	storesFiles := map[string]bool{}
	for _, claim := range known.claims {
		namespace, _, _ := strings.Cut(claim, "/")
		storesFiles[namespace] = true
	}
	listed := map[string]bool{}
	for _, entry := range known.withoutFiles {
		switch {
		case entry.Reason == "":
			report("%s: listed without a reason", entry.Project)
		case listed[entry.Project]:
			report("%s: listed twice", entry.Project)
		case !slices.Contains(projects, entry.Project):
			report("%s: listed, but it has no folder", entry.Project)
		case storesFiles[entry.Project]:
			report("%s: listed without files, but the restore copies its files", entry.Project)
		}
		listed[entry.Project] = true
	}
	for _, project := range projects {
		if !listed[project] && !storesFiles[project] {
			report("%s: nobody decided about its files. Add its claims to scripts/restored-volumes.yaml, or the project to projects-without-files.yaml", project)
		}
	}

	// The databases declared here have a check of their own
	// (scripts/tests/test-restored-databases-list.sh). What is left are the stores
	// of databases in the projects' own repositories.
	declared, used, unused := map[string]bool{}, map[string]bool{}, map[string][]string{}
	for _, o := range objects {
		if !o.is("postgresql.cnpg.io", "Cluster") {
			continue
		}
		declared[o.id()] = true
		var spec struct {
			Plugins []struct {
				Parameters map[string]string `yaml:"parameters"`
			} `yaml:"plugins"`
		}
		if err := o.Spec.Decode(&spec); err != nil {
			report("%s: unreadable database: %v", o.id(), err)
		}
		for _, plugin := range spec.Plugins {
			used[o.Metadata.Namespace+"/"+plugin.Parameters["barmanObjectName"]] = true
		}
	}
	for _, o := range objects {
		if o.is("barmancloud.cnpg.io", "ObjectStore") && !used[o.id()] {
			unused[o.Metadata.Namespace] = append(unused[o.Metadata.Namespace], o.Metadata.Name)
		}
	}
	for namespace, stores := range unused {
		restored := 0
		for _, database := range known.databases {
			if strings.HasPrefix(database, namespace+"/") && !declared[database] {
				restored++
			}
		}
		if len(stores) > restored {
			report("%s: backs up to %s, but scripts/restored-databases.yaml has %d of its databases", namespace, strings.Join(stores, " and "), restored)
		}
	}
	slices.Sort(found)
	return found
}

func TestEveryHostedProjectIsOnTheRestoreLists(t *testing.T) {
	t.Parallel()
	projects, objects := folders(t), production(t)
	stores := 0
	for _, o := range objects {
		if o.is("barmancloud.cnpg.io", "ObjectStore") {
			stores++
		}
	}
	if len(projects) < 5 || stores < 5 {
		t.Errorf("found %d projects and %d archives, fewer than production has; is the test still reading them?", len(projects), stores)
	}
	for _, problem := range problems(projects, objects, readLists(t)) {
		t.Error(problem)
	}
}

// shop declares its database here, and guests has it in its own repository.
const example = `
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: orders, namespace: shop}
spec: {plugins: [{name: barman-cloud.cloudnative-pg.io, parameters: {barmanObjectName: store}}]}
---
apiVersion: barmancloud.cnpg.io/v1
kind: ObjectStore
metadata: {name: store, namespace: shop}
---
apiVersion: barmancloud.cnpg.io/v1
kind: ObjectStore
metadata: {name: archive, namespace: guests}
`

func TestEachForgottenProjectIsNoticed(t *testing.T) {
	t.Parallel()
	const second = "---\napiVersion: barmancloud.cnpg.io/v1\nkind: ObjectStore\nmetadata: {name: second, namespace: guests}\n"
	for name, test := range map[string]struct {
		change func(*lists)
		folder string // One more project.
		more   string // One more manifest.
		want   string
	}{
		"complete":                 {},
		"new project":              {folder: "bakery", want: "bakery: nobody decided about its files"},
		"new project with files":   {folder: "bakery", change: func(l *lists) { l.claims = append(l.claims, "bakery/photos") }},
		"new project without":      {folder: "bakery", change: func(l *lists) { l.withoutFiles = append(l.withoutFiles, withoutFiles{"bakery", "made up"}) }},
		"a longer project name":    {folder: "guest", want: "guest: nobody decided about its files"},
		"no reason":                {change: func(l *lists) { l.withoutFiles[0].Reason = "" }, want: "shop: listed without a reason"},
		"listed twice":             {change: func(l *lists) { l.withoutFiles = append(l.withoutFiles, l.withoutFiles[0]) }, want: "shop: listed twice"},
		"project gone":             {change: func(l *lists) { l.withoutFiles = append(l.withoutFiles, withoutFiles{"gone", "made up"}) }, want: "gone: listed, but it has no folder"},
		"files after all":          {change: func(l *lists) { l.claims = append(l.claims, "shop/photos") }, want: "shop: listed without files, but"},
		"claim gone":               {change: func(l *lists) { l.claims = nil }, want: "guests: nobody decided about its files"},
		"database not listed":      {change: func(l *lists) { l.databases = []string{"shop/orders"} }, want: "guests: backs up to archive, but"},
		"database of another":      {change: func(l *lists) { l.databases = []string{"shop/orders", "guests-2/db"} }, want: "guests: backs up to archive, but"},
		"second database":          {more: second, want: "guests: backs up to archive and second, but"},
		"second database, listed":  {more: second, change: func(l *lists) { l.databases = append(l.databases, "guests/other") }},
		"declared one is no cover": {more: strings.NewReplacer("name: second", "name: extra", "guests", "shop").Replace(second), want: "shop: backs up to extra, but"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			objects, err := parse([]byte(example + test.more))
			if err != nil {
				t.Fatal(err)
			}
			known := lists{
				claims:       []string{"guests/photos"},
				databases:    []string{"shop/orders", "guests/guests-db"},
				withoutFiles: []withoutFiles{{"shop", "made up"}},
			}
			if test.change != nil {
				test.change(&known)
			}
			projects := []string{"guests", "shop"}
			if test.folder != "" {
				projects = append(projects, test.folder)
			}
			found := problems(projects, objects, known)
			if test.want == "" && len(found) != 0 || test.want != "" && (len(found) != 1 || !strings.Contains(found[0], test.want)) {
				t.Errorf("want %q, got %q", test.want, found)
			}
		})
	}
}
