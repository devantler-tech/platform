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
	cnpg    = cnpgGroup + "/"
	fluxAPI = "kustomize.toolkit.fluxcd.io/"

	cnpgGroup   = "postgresql.cnpg.io"
	barmanGroup = "barmancloud.cnpg.io"

	// The address of the storage outside the cluster, and the ConfigMap that sets it.
	endpointSetting   = "r2_endpoint"
	settingsNamespace = "flux-system"
	settingsName      = "variables-base"
	settings          = settingsNamespace + "/" + settingsName
)

var (
	// outside matches the address of storage outside the cluster.
	outside = regexp.MustCompile(`^https://[a-z0-9]+(\.[a-z]+)?\.r2\.cloudflarestorage\.com$`)
	// archiveName is the one field that names the archive a database writes to.
	archiveName = regexp.MustCompile(`^/spec/plugins/[0-9]+/parameters/serverName$`)
)

type object struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"metadata"`
	Spec       yaml.Node      `yaml:"spec"`
	Data       map[string]any `yaml:"data"`
	StringData map[string]any `yaml:"stringData"`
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

// production returns every stage that Flux applies in production, and every object
// in their folders.
func production(t *testing.T) (stages, all []object) {
	t.Helper()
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
		stages = append(stages, stage)
		all = append(all, render(t, spec.Path)...)
	}
	return stages, all
}

// problems returns the databases it found, and one line per problem.
func problems(stages, objects []object, list []leftOut) (map[string]bool, []string) {
	found := endpointProblems(objects)
	for _, stage := range stages {
		found = append(found, stageProblems(stage)...)
	}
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
		case o.Kind == "ObjectStore" && strings.HasPrefix(o.APIVersion, barmanGroup+"/"):
			stores[o.id()] = true
			var spec struct {
				Configuration struct {
					Endpoint string `yaml:"endpointURL"`
				} `yaml:"configuration"`
			}
			if err := o.Spec.Decode(&spec); err != nil {
				report("%s: unreadable archive: %v", o.id(), err)
			} else if endpoint := spec.Configuration.Endpoint; endpoint != "${"+endpointSetting+"}" && !outside.MatchString(endpoint) {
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
	return databases, found
}

// patch is one entry of spec.patches of a Flux Kustomization.
type patch struct {
	Patch  string `yaml:"patch"`
	Target *struct {
		Group       string `yaml:"group"`
		Kind        string `yaml:"kind"`
		Name        string `yaml:"name"`
		Namespace   string `yaml:"namespace"`
		Labels      string `yaml:"labelSelector"`
		Annotations string `yaml:"annotationSelector"`
	} `yaml:"target"`
}

// selects tells whether a field of a patch's target matches a value. Flux reads the
// field as a regular expression for the whole value, and an empty one matches all.
func selects(field, value string) (bool, error) {
	if field == "" {
		return true, nil
	}
	return regexp.MatchString("^(?:"+field+")$", value)
}

// names returns the name of each object of this kind that the patch could change.
// Without a target, the patch's own body says what it changes.
func (p patch) names(group, kind string) ([]string, error) {
	if p.Target != nil {
		inGroup, groupErr := selects(p.Target.Group, group)
		ofKind, kindErr := selects(p.Target.Kind, kind)
		if err := errors.Join(groupErr, kindErr); err != nil || !inGroup || !ofKind {
			return nil, err
		}
		return []string{p.Target.Name}, nil
	}
	bodies, err := parse([]byte(p.Patch))
	var names []string
	for _, body := range bodies {
		if strings.HasPrefix(body.APIVersion, group+"/") && body.Kind == kind {
			names = append(names, body.Metadata.Name)
		}
	}
	return names, err
}

// targetsArchiveSettings reports whether a stage patch can reach the ConfigMap
// that supplies the storage address.
func (p patch) targetsArchiveSettings() (bool, error) {
	if p.Target != nil {
		names, err := p.names("", "ConfigMap")
		if err != nil || len(names) == 0 {
			return false, err
		}
		inName, nameErr := selects(names[0], settingsName)
		inNamespace, namespaceErr := selects(p.Target.Namespace, settingsNamespace)
		return inName && inNamespace, errors.Join(nameErr, namespaceErr)
	}
	bodies, err := parse([]byte(p.Patch))
	if err != nil {
		return false, err
	}
	for _, body := range bodies {
		if body.APIVersion == "v1" && body.Kind == "ConfigMap" && body.Metadata.Name == settingsName &&
			(body.Metadata.Namespace == "" || body.Metadata.Namespace == settingsNamespace) {
			return true, nil
		}
	}
	return false, nil
}

// stageProblems reports what a production stage changes after its folder is
// rendered. This test does not see those changes, so it allows none that matter here.
func stageProblems(o object) []string {
	var spec struct {
		Patches   []patch `yaml:"patches"`
		PostBuild struct {
			Substitute map[string]string `yaml:"substitute"`
		} `yaml:"postBuild"`
	}
	if err := o.Spec.Decode(&spec); err != nil {
		return []string{fmt.Sprintf("stage %s: unreadable: %v", o.id(), err)}
	}
	var found []string
	if _, set := spec.PostBuild.Substitute[endpointSetting]; set {
		found = append(found, fmt.Sprintf("stage %s: sets %s, which only %s may set", o.id(), endpointSetting, settings))
	}
	for number, patch := range spec.Patches {
		for _, kind := range [][2]string{{cnpgGroup, "Cluster"}, {cnpgGroup, "ScheduledBackup"}, {barmanGroup, "ObjectStore"}} {
			if names, err := patch.names(kind[0], kind[1]); err != nil || len(names) != 0 {
				found = append(found, fmt.Sprintf("stage %s: patch %d could change an object of the kind %s, so make the change in the manifests (%v)", o.id(), number+1, kind[1], err))
			}
		}
		if changes, err := patch.targetsArchiveSettings(); err != nil || changes {
			found = append(found, fmt.Sprintf("stage %s: patch %d could change %s, so make the change in the manifests (%v)", o.id(), number+1, settings, err))
		}
	}
	return found
}

// tenantProblems reports a tenant's database that is patched without an archive
// name, and every patch of a database that this test cannot judge.
//
// The name must come from an add or replace of the serverName field itself. Anything
// else that touches the plugins is refused on purpose, even when it names the
// archive: this way there is one place to look for the name, and nothing can take it
// away again.
func tenantProblems(o object) []string {
	var spec struct {
		Patches []patch `yaml:"patches"`
	}
	if err := o.Spec.Decode(&spec); err != nil {
		return []string{fmt.Sprintf("%s: unreadable patches: %v", o.id(), err)}
	}
	var found []string
	named := map[string]bool{}
	for number, patch := range spec.Patches {
		refuse := func(reason string, values ...any) {
			found = append(found, fmt.Sprintf("%s: patch %d of a database %s", o.id(), number+1, fmt.Sprintf(reason, values...)))
		}
		names, err := patch.names(cnpgGroup, "Cluster")
		if err != nil {
			refuse("cannot be read: %v", err)
		}
		if len(names) == 0 {
			continue
		}
		if t := patch.Target; t != nil && (t.Kind == "" || t.Name == "" || t.Namespace != "" || t.Labels != "" || t.Annotations != "") {
			refuse("must select it by its kind and name only")
			continue
		}
		for _, name := range names {
			if _, seen := named[name]; !seen {
				named[name] = false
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
				switch {
				case operation.Op == "test":
				case operation.Op != "add" && operation.Op != "replace":
					refuse("uses %q, want add or replace", operation.Op)
				case archiveName.MatchString(operation.Path) && value != "":
					named[patch.Target.Name] = true
				case operation.Path == "" || operation.Path == "/spec" || strings.HasPrefix(operation.Path+"/", "/spec/plugins/"):
					refuse("changes %q, want only the name of the archive there", operation.Path)
				}
			}
			continue
		}
		bodies, err := parse([]byte(patch.Patch))
		if err != nil {
			refuse("cannot be read: %v", err)
		}
		for _, body := range bodies {
			var changed map[string]any
			if err := body.Spec.Decode(&changed); err != nil && !body.Spec.IsZero() {
				refuse("cannot be read: %v", err)
			}
			if _, touched := changed["plugins"]; touched || changed["$patch"] != nil {
				refuse("changes its plugins, want only the name of the archive there")
			}
		}
	}
	for name, ok := range named {
		if !ok {
			found = append(found, fmt.Sprintf("%s/%s: patched here without the name of its archive", o.Metadata.Namespace, name))
		}
	}
	return found
}

// endpointProblems reports production's storage address when it is inside the
// cluster, missing, or set in a second place. It never prints a Secret's value.
func endpointProblems(objects []object) []string {
	var found []string
	set := false
	for _, o := range objects {
		value, inData := o.Data[endpointSetting]
		_, inStringData := o.StringData[endpointSetting]
		switch address, _ := value.(string); {
		case !inData && !inStringData:
		case o.Kind != "ConfigMap" || o.id() != settings:
			found = append(found, fmt.Sprintf("%s: sets %s, which only %s may set", o.id(), endpointSetting, settings))
		case !outside.MatchString(address):
			set = true
			found = append(found, fmt.Sprintf("%s: %s is not outside the cluster: %q", o.id(), endpointSetting, address))
		default:
			set = true
		}
	}
	if !set {
		found = append(found, fmt.Sprintf("%s: does not set %s", settings, endpointSetting))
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
	stages, objects := production(t)
	databases, found := problems(stages, objects, readList(t))
	// An unrelated database cannot stand in for one the render missed.
	for _, id := range []string{
		"ate-system/substrate-db",
		"business-site/business-site-portal-db",
		"customer-identity/customer-identity-db",
		"kagent/kagent-db",
		"mattermost/mattermost-db",
		"observability/coroot-db",
		"testkube/testkube-db",
		"umami/umami-db",
	} {
		if !databases[id] {
			t.Errorf("missing production database %s", id)
		}
	}
	for _, problem := range found {
		t.Error(problem)
	}
}

const complete = `
apiVersion: v1
kind: ConfigMap
metadata: {name: variables-base, namespace: flux-system}
data: {r2_endpoint: "https://0a1b.r2.cloudflarestorage.com"}
---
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
	byName = "must select it by its kind and name only"
	last   = ", value: guests-1}]\"\n"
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
		stage    string // The spec of a production stage.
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
		"tenant without a name":  {old: "/spec/plugins/0/parameters/serverName", new: "/spec/externalClusters/0/plugin/parameters/serverName", want: "tenant/guests: patched here without"},
		"archive in the cluster": {old: "${r2_endpoint}", new: "http://rustfs.storage.svc:9000", want: "not in storage outside the cluster"},
		"archive by address":     {old: "${r2_endpoint}", new: "https://10.0.0.1", want: "not in storage outside the cluster"},
		"archive without a home": {old: "endpointURL", new: "other", want: "not in storage outside the cluster"},
		"archive written out":    {old: "${r2_endpoint}", new: "https://0a1b.eu.r2.cloudflarestorage.com"},
		"address in the cluster": {old: "https://0a1b.r2.cloudflarestorage.com", new: "http://rustfs.storage.svc:9000", want: "r2_endpoint is not outside the cluster"},
		"address not set":        {old: "data: {r2_endpoint", new: "data: {other", want: "does not set r2_endpoint"},
		"address set twice":      {old: "---\napiVersion: barmancloud", new: "---\nkind: Secret\nmetadata: {name: more, namespace: flux-system}\nstringData: {r2_endpoint: made-up}\n---\napiVersion: barmancloud", want: "flux-system/more: sets r2_endpoint"},
		"address set by a stage": {stage: "postBuild: {substitute: {r2_endpoint: made-up}}", want: "stage flux-system/apps: sets r2_endpoint"},

		"stage patches a database": {stage: "patches: [{target: {kind: Cluster}, patch: '[]'}]", want: "of the kind Cluster"},
		"stage patches a schedule": {stage: "patches: [{patch: '{apiVersion: postgresql.cnpg.io/v1, kind: ScheduledBackup, metadata: {name: daily}}'}]", want: "of the kind ScheduledBackup"},
		"stage patches an archive": {stage: "patches: [{target: {group: barmancloud.cnpg.io}, patch: '[]'}]", want: "of the kind ObjectStore"},
		"stage patches a service":  {stage: "patches: [{target: {kind: Service}, patch: '[]'}, {patch: '{apiVersion: v1, kind: Service}'}]"},
		"stage targets the storage settings": {
			stage: "patches: [{target: {kind: ConfigMap, name: variables-base}, patch: '[{op: remove, path: /data/r2_endpoint}]'}]",
			want:  "could change flux-system/variables-base",
		},
		"stage patches the storage settings without a target": {
			stage: "patches: [{patch: '{apiVersion: v1, kind: ConfigMap, metadata: {name: variables-base, namespace: flux-system}, data: {r2_endpoint: made-up}}'}]",
			want:  "could change flux-system/variables-base",
		},
		"stage targets every ConfigMap": {
			stage: "patches: [{target: {kind: ConfigMap}, patch: '[]'}]",
			want:  "could change flux-system/variables-base",
		},
		"stage targets a storage settings name pattern": {
			stage: "patches: [{target: {kind: ConfigMap, name: 'variables-.*'}, patch: '[]'}]",
			want:  "could change flux-system/variables-base",
		},
		"stage patches another ConfigMap": {
			stage: "patches: [{target: {kind: ConfigMap, name: other}, patch: '[]'}, {patch: '{apiVersion: v1, kind: ConfigMap, metadata: {name: other}}'}]",
		},
		"stage targets a ConfigMap in another namespace": {
			stage: "patches: [{target: {kind: ConfigMap, name: variables-base, namespace: other}, patch: '[]'}]",
		},

		"target without a kind":   {old: "kind: Cluster, name: guests", new: "name: guests", want: byName},
		"target without a name":   {old: "kind: Cluster, name: guests", new: "kind: Cluster", want: byName},
		"target with a namespace": {old: "kind: Cluster, name: guests", new: "kind: Cluster, name: guests, namespace: other", want: byName},
		"target with a label":     {old: "kind: Cluster, name: guests", new: "kind: Cluster, name: guests, labelSelector: a=b", want: byName},
		"unreadable target":       {old: "kind: Cluster, name: guests", new: "kind: '(', name: guests", want: "cannot be read"},
		"kind as an expression":   {old: last, new: last + "    - target: {kind: Clust.*, name: menus}\n      patch: '{spec: {instances: 3}}'\n", want: "tenant/menus: patched here without"},
		"another kind":            {old: "kind: Cluster, name: guests", new: "kind: Service, name: guests"},
		"another group":           {old: last, new: last + "    - target: {group: '.+\\.example\\.org'}\n      patch: '{spec: {instances: 3}}'\n"},
		"only a body":             {old: last, new: last + bodyOnly, want: "tenant/menus: patched here without"},
		"body of another group":   {old: last, new: last + strings.Replace(bodyOnly, "postgresql.cnpg.io", "example.org", 1)},

		"name emptied":        {old: last, new: ", value: guests-1}, {op: replace, path: /spec/plugins/0/parameters/serverName, value: ''}]\"\n", want: "changes \"/spec/plugins/0/parameters/serverName\""},
		"name removed":        {old: last, new: ", value: guests-1}, {op: remove, path: /spec/plugins/0/parameters/serverName}]\"\n", want: "uses \"remove\""},
		"name moved away":     {old: last, new: ", value: guests-1}, {op: move, from: /spec/plugins/0/parameters/serverName, path: /spec/old}]\"\n", want: "uses \"move\""},
		"parameters replaced": {old: last, new: ", value: guests-1}, {op: replace, path: /spec/plugins/0/parameters, value: {serverName: guests-2}}]\"\n", want: "changes \"/spec/plugins/0/parameters\""},
		"plugins replaced":    {old: last, new: last + merged, want: "changes its plugins"},
		"other field changed": {old: last, new: ", value: guests-1}, {op: test, path: /spec/instances, value: 2}, {op: replace, path: /spec/instances, value: 3}]\"\n"},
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
			stage, err := parse([]byte("apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata: {name: apps, namespace: flux-system}\nspec: {" + test.stage + "}\n"))
			if err != nil {
				t.Fatal(err)
			}
			_, found := problems(stage, objects, test.list)
			if test.want == "" && len(found) != 0 || test.want != "" && (len(found) != 1 || !strings.Contains(found[0], test.want)) {
				t.Errorf("want %q, got %q", test.want, found)
			}
		})
	}
}
