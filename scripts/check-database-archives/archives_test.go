// Package archives checks that every CloudNativePG database in production either
// has an archive outside the cluster or is listed with the reason why it has none.
//
// It reads no other kind of database. FleetDM's MySQL, which a chart brings, is
// not covered here.
//
// Databases in tenants' own repositories are not rendered here. For those it only
// checks the ones this repository patches: such a patch must name their archive.
package archives

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	root    = "../.."
	barman  = "barman-cloud.cloudnative-pg.io"
	cnpg    = "postgresql.cnpg.io/"
	fluxAPI = "kustomize.toolkit.fluxcd.io/"
)

// outside matches the storage outside the cluster that an archive may use.
var outside = regexp.MustCompile(`^(\$\{r2_endpoint\}|https://[a-z0-9]+(\.[a-z]+)?\.r2\.cloudflarestorage\.com)$`)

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

type leftOut struct {
	Database string `yaml:"database"`
	Lost     string `yaml:"lost"`
	Reason   string `yaml:"reason"`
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

// production returns every object of every stage that Flux applies in production.
func production(t *testing.T) []object {
	t.Helper()
	var all []object
	for _, stage := range render(t, "clusters/prod") {
		if stage.Kind != "Kustomization" || !strings.HasPrefix(stage.APIVersion, fluxAPI) {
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

// problems returns the number of databases it found, and one line per problem.
func problems(objects []object, list []leftOut) (int, []string) {
	var found []string
	report := func(format string, values ...any) { found = append(found, fmt.Sprintf(format, values...)) }
	stores, scheduled, listed, databases := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}

	for _, entry := range list {
		if entry.Lost == "" || entry.Reason == "" {
			report("%s: listed without what is lost or why", entry.Database)
		}
		if listed[entry.Database] {
			report("%s: listed twice", entry.Database)
		}
		listed[entry.Database] = true
	}
	for _, o := range objects {
		switch {
		case o.Kind == "ObjectStore" && strings.HasPrefix(o.APIVersion, "barmancloud.cnpg.io/"):
			stores[o.id()] = true
			var spec struct {
				Configuration struct {
					Endpoint string `yaml:"endpointURL"`
				} `yaml:"configuration"`
			}
			if err := o.Spec.Decode(&spec); err != nil {
				report("%s: unreadable archive: %v", o.id(), err)
			} else if !outside.MatchString(spec.Configuration.Endpoint) {
				report("%s: archive is not in storage outside the cluster: %q", o.id(), spec.Configuration.Endpoint)
			}
		case o.Kind == "ScheduledBackup" && strings.HasPrefix(o.APIVersion, cnpg):
			var spec struct {
				Cluster struct {
					Name string `yaml:"name"`
				} `yaml:"cluster"`
				Method  string `yaml:"method"`
				Suspend bool   `yaml:"suspend"`
				Plugin  struct {
					Name string `yaml:"name"`
				} `yaml:"pluginConfiguration"`
			}
			if err := o.Spec.Decode(&spec); err != nil {
				report("%s: unreadable backup schedule: %v", o.id(), err)
				continue
			}
			if !spec.Suspend && spec.Method == "plugin" && spec.Plugin.Name == barman {
				scheduled[o.Metadata.Namespace+"/"+spec.Cluster.Name] = true
			}
		case o.Kind == "Kustomization" && strings.HasPrefix(o.APIVersion, fluxAPI):
			found = append(found, tenantProblems(o)...)
		}
	}
	for _, o := range objects {
		if o.Kind != "Cluster" || !strings.HasPrefix(o.APIVersion, cnpg) {
			continue
		}
		databases[o.id()] = true
		var spec struct {
			Plugins []struct {
				Name       string            `yaml:"name"`
				Enabled    *bool             `yaml:"enabled"`
				Archiver   bool              `yaml:"isWALArchiver"`
				Parameters map[string]string `yaml:"parameters"`
			} `yaml:"plugins"`
		}
		if err := o.Spec.Decode(&spec); err != nil {
			report("%s: unreadable database: %v", o.id(), err)
			continue
		}
		store := ""
		for _, plugin := range spec.Plugins {
			if plugin.Name == barman && plugin.Archiver && (plugin.Enabled == nil || *plugin.Enabled) {
				store = plugin.Parameters["barmanObjectName"]
			}
		}
		switch {
		case store == "" && !listed[o.id()]:
			report("%s: has no archive and no reason in without-archive.yaml", o.id())
		case store != "" && listed[o.id()]:
			report("%s: has an archive, so remove it from without-archive.yaml", o.id())
		case store != "" && !stores[o.Metadata.Namespace+"/"+store]:
			report("%s: its archive %s is not declared", o.id(), store)
		case store != "" && !scheduled[o.id()]:
			report("%s: has an archive, but no scheduled backup to start from", o.id())
		}
	}
	for database := range listed {
		if !databases[database] {
			report("%s: listed, but no manifest declares it", database)
		}
	}
	slices.Sort(found)
	return len(databases), found
}

// selects tells whether a field of a patch's target matches a value. Flux reads the
// field as a regular expression for the whole value, and an empty one matches all.
func selects(field, value string) (bool, error) {
	if field == "" {
		return true, nil
	}
	return regexp.MatchString("^(?:"+field+")$", value)
}

// tenantProblems reports a tenant's database that is patched without an archive name.
//
// The name must come from a JSON patch of the serverName field itself. A merge
// patch, or a patch of a whole parameters map, is refused on purpose, even when it
// names the archive: this way there is one place to look for the name. The patches
// count in their order, so a later one that removes or replaces the name wins.
func tenantProblems(o object) []string {
	var spec struct {
		Patches []struct {
			Patch  string `yaml:"patch"`
			Target *struct {
				Group string `yaml:"group"`
				Kind  string `yaml:"kind"`
				Name  string `yaml:"name"`
			} `yaml:"target"`
		} `yaml:"patches"`
	}
	if err := o.Spec.Decode(&spec); err != nil {
		return []string{fmt.Sprintf("%s: unreadable patches: %v", o.id(), err)}
	}
	var found []string
	report := func(format string, values ...any) { found = append(found, fmt.Sprintf(format, values...)) }
	named := map[string]string{} // Database to the path of its archive's name, if it has one.
	for number, patch := range spec.Patches {
		if patch.Target != nil {
			group, groupErr := selects(patch.Target.Group, "postgresql.cnpg.io")
			kind, kindErr := selects(patch.Target.Kind, "Cluster")
			if err := errors.Join(groupErr, kindErr); err != nil {
				report("%s: patch %d has an unreadable target: %v", o.id(), number+1, err)
				continue
			}
			if !group || !kind {
				continue
			}
			if patch.Target.Kind == "" {
				report("%s: patch %d has a target without a kind, which could be a database", o.id(), number+1)
				continue
			}
			if _, seen := named[patch.Target.Name]; !seen {
				named[patch.Target.Name] = ""
			}
		}
		var operations []struct {
			Op    string `yaml:"op"`
			Path  string `yaml:"path"`
			Value any    `yaml:"value"`
		}
		if patch.Target != nil && yaml.Unmarshal([]byte(patch.Patch), &operations) == nil {
			for _, operation := range operations {
				value, _ := operation.Value.(string)
				switch path := named[patch.Target.Name]; {
				case operation.Op == "test":
				case (operation.Op == "add" || operation.Op == "replace") && strings.HasSuffix(operation.Path, "/parameters/serverName"):
					named[patch.Target.Name] = ""
					if value != "" {
						named[patch.Target.Name] = operation.Path
					}
				case path == operation.Path || strings.HasPrefix(path, operation.Path+"/"):
					named[patch.Target.Name] = ""
				}
			}
			continue
		}
		bodies, err := parse([]byte(patch.Patch))
		if err != nil {
			report("%s: patch %d is unreadable: %v", o.id(), number+1, err)
			continue
		}
		for _, body := range bodies {
			name := body.Metadata.Name
			if patch.Target != nil {
				name = patch.Target.Name
			} else if body.Kind != "Cluster" {
				continue
			}
			var changed struct {
				Plugins yaml.Node `yaml:"plugins"`
			}
			if err := body.Spec.Decode(&changed); err != nil && !body.Spec.IsZero() {
				report("%s: patch %d is unreadable: %v", o.id(), number+1, err)
				continue
			}
			if _, seen := named[name]; !seen || !changed.Plugins.IsZero() {
				named[name] = ""
			}
		}
	}
	for name, path := range named {
		if path == "" {
			report("%s/%s: patched here without the name of its archive", o.Metadata.Namespace, name)
		}
	}
	return found
}

func readList(t *testing.T) []leftOut {
	t.Helper()
	data, err := os.ReadFile("without-archive.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var list []leftOut
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&list); err != nil {
		t.Fatal(err)
	}
	return list
}

func TestEveryDatabaseHasAnArchiveOrAReason(t *testing.T) {
	t.Parallel()
	count, found := problems(production(t), readList(t))
	if count < 8 {
		t.Errorf("found %d databases, fewer than production has; is the test still reading the manifests?", count)
	}
	for _, problem := range found {
		t.Error(problem)
	}
}

const complete = `
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: orders, namespace: shop}
spec: {plugins: [{name: barman-cloud.cloudnative-pg.io, isWALArchiver: true, parameters: {barmanObjectName: store}}]}
---
apiVersion: barmancloud.cnpg.io/v1
kind: ObjectStore
metadata: {name: store, namespace: shop}
spec: {configuration: {endpointURL: "${r2_endpoint}"}}
---
apiVersion: postgresql.cnpg.io/v1
kind: ScheduledBackup
metadata: {name: daily, namespace: shop}
spec: {cluster: {name: orders}, method: plugin, suspend: false, pluginConfiguration: {name: barman-cloud.cloudnative-pg.io}}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: tenant, namespace: tenant}
spec:
  patches:
    - target: {kind: Cluster, name: guests}
      patch: "[{op: add, path: /spec/plugins/0/parameters/serverName, value: guests-1}]"
`

const (
	unnamed = "tenant/guests: patched here without"
	last    = ", value: guests-1}]\"\n"
	// A patch without a target, which names the database in its body.
	bodyOnly = "    - patch: '{apiVersion: postgresql.cnpg.io/v1, kind: Cluster, metadata: {name: menus}, spec: {instances: 3}}'\n"
	merged   = "    - target: {kind: Cluster, name: guests}\n" +
		"      patch: '{kind: Cluster, metadata: {name: guests}, spec: {plugins: [{name: barman-cloud.cloudnative-pg.io, parameters: {serverName: guests-2}}]}}'\n"
)

func TestEachMistakeIsNoticed(t *testing.T) {
	t.Parallel()
	listed := []leftOut{{Database: "shop/orders", Lost: "orders", Reason: "made up"}}
	for name, test := range map[string]struct {
		old, new string
		list     []leftOut
		want     string
	}{
		"complete":               {},
		"no archive":             {old: "plugins: [{", new: "other: [{", want: "has no archive and no reason"},
		"not the archiver":       {old: "isWALArchiver: true", new: "isWALArchiver: false", want: "has no archive and no reason"},
		"plugin switched off":    {old: "isWALArchiver: true", new: "isWALArchiver: true, enabled: false", want: "has no archive and no reason"},
		"no archive, but listed": {old: "plugins: [{", new: "other: [{", list: listed},
		"archive and listed":     {list: listed, want: "remove it from without-archive.yaml"},
		"unknown store":          {old: "{name: store,", new: "{name: other,", want: "archive store is not declared"},
		"store elsewhere":        {old: "{name: store, namespace: shop}", new: "{name: store, namespace: other}", want: "archive store is not declared"},
		"backup suspended":       {old: "suspend: false", new: "suspend: true", want: "no scheduled backup"},
		"backup of another":      {old: "cluster: {name: orders}", new: "cluster: {name: other}", want: "no scheduled backup"},
		"listed without reason":  {old: "plugins: [{", new: "other: [{", list: []leftOut{{Database: "shop/orders", Lost: "orders"}}, want: "without what is lost or why"},
		"listed twice":           {old: "plugins: [{", new: "other: [{", list: append(slices.Clone(listed), listed...), want: "listed twice"},
		"listed, but gone":       {list: []leftOut{{Database: "shop/gone", Lost: "nothing", Reason: "made up"}}, want: "no manifest declares it"},
		"tenant without a name":  {old: "parameters/serverName", new: "parameters/other", want: unnamed},
		"archive in the cluster": {old: "${r2_endpoint}", new: "http://rustfs.storage.svc:9000", want: "not in storage outside the cluster"},
		"archive by address":     {old: "${r2_endpoint}", new: "https://10.0.0.1", want: "not in storage outside the cluster"},
		"archive without a home": {old: "endpointURL", new: "other", want: "not in storage outside the cluster"},
		"archive written out":    {old: "${r2_endpoint}", new: "https://0a1b.r2.cloudflarestorage.com"},
		"target without a kind":  {old: "kind: Cluster, name: guests", new: "name: guests", want: "target without a kind"},
		"kind as an expression":  {old: last, new: last + "    - target: {kind: Clust.*, name: menus}\n      patch: '{spec: {instances: 3}}'\n", want: "tenant/menus: patched here without"},
		"another group":          {old: last, new: last + "    - target: {group: '.+\\.example\\.org'}\n      patch: '{spec: {instances: 3}}'\n"},
		"unreadable target":      {old: "kind: Cluster, name: guests", new: "kind: '(', name: guests", want: "unreadable target"},
		"another kind":           {old: "kind: Cluster, name: guests", new: "kind: Service, name: guests"},
		"only a body":            {old: last, new: last + bodyOnly, want: "tenant/menus: patched here without"},
		"name emptied":           {old: last, new: ", value: guests-1}, {op: replace, path: /spec/plugins/0/parameters/serverName, value: ''}]\"\n", want: unnamed},
		"name removed":           {old: last, new: ", value: guests-1}, {op: remove, path: /spec/plugins/0/parameters/serverName}]\"\n", want: unnamed},
		"parameters replaced":    {old: last, new: ", value: guests-1}, {op: replace, path: /spec/plugins/0/parameters, value: {serverName: guests-2}}]\"\n", want: unnamed},
		"plugins replaced later": {old: last, new: last + merged, want: unnamed},
		"named again":            {old: last, new: ", value: ''}, {op: replace, path: /spec/plugins/0/parameters/serverName, value: guests-2}]\"\n"},
		"another field removed":  {old: last, new: ", value: guests-1}, {op: remove, path: /spec/plugins/0/parameters/serverNameOld}]\"\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if test.old != "" && strings.Count(complete, test.old) != 1 {
				t.Fatalf("%q is not in the example exactly once", test.old)
			}
			objects, err := parse([]byte(strings.Replace(complete, test.old, test.new, 1)))
			if err != nil {
				t.Fatal(err)
			}
			_, found := problems(objects, test.list)
			if test.want == "" && len(found) != 0 || test.want != "" && (len(found) != 1 || !strings.Contains(found[0], test.want)) {
				t.Errorf("want %q, got %q", test.want, found)
			}
		})
	}
}
