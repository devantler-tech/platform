package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	yamlstream "gopkg.in/yaml.v3"
	"sigs.k8s.io/yaml"
)

// tenantDeclaredDatabases are reviewed members whose Cluster manifests live in
// their tenant repositories, outside this repository's k8s tree.
var tenantDeclaredDatabases = map[string]bool{"wedding-app/wedding-db": true}

// yamlDocuments decodes every document of a YAML stream, including one after a
// commented separator, into the same JSON-typed objects the gate reads.
func yamlDocuments(data []byte) ([]object, error) {
	decoder := yamlstream.NewDecoder(bytes.NewReader(data))
	var documents []object
	for {
		var node yamlstream.Node
		if err := decoder.Decode(&node); errors.Is(err, io.EOF) {
			return documents, nil
		} else if err != nil {
			return nil, err
		}
		raw, err := yamlstream.Marshal(&node)
		if err != nil {
			return nil, err
		}
		var document object
		if err = yaml.Unmarshal(raw, &document); err != nil {
			return nil, err
		}
		documents = append(documents, document)
	}
}

// declaredDatabases reads every CloudNativePG Cluster this repository declares,
// keyed by namespace/name, with an overlay's member count applied.
func declaredDatabases(t *testing.T, root string) map[string]object {
	t.Helper()
	declared, overrides := map[string]object{}, map[string]float64{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || (filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), "postgresql.cnpg.io/") {
			return err
		}
		documents, err := yamlDocuments(data)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for _, manifest := range documents {
			if text(manifest, "kind") != "Cluster" || !strings.HasPrefix(text(manifest, "apiVersion"), "postgresql.cnpg.io/") {
				continue
			}
			namespace := text(manifest, "metadata", "namespace")
			key := namespace + "/" + text(manifest, "metadata", "name")
			instances, ok := value(manifest, "spec", "instances").(float64)
			if strings.Contains(filepath.ToSlash(path), "/patches/") {
				// An overlay patch is partial: it counts only where it sets the members.
				if ok {
					overrides[key] = instances
				}
				continue
			}
			if _, seen := declared[key]; seen || !ok || namespace == "" {
				t.Fatalf("%s: database %s has no single, namespaced member count", path, key)
			}
			declared[key] = manifest
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for key, instances := range overrides {
		if _, ok := declared[key]; !ok {
			t.Fatalf("a patch sets the members of undeclared database %s", key)
		}
		valueObject(declared[key], "spec")["instances"] = instances
	}
	return declared
}

// TestReviewedDatabaseProfileMatchesDeclaredClusters fails the change that adds
// a database or moves its declared member count without updating the reviewed
// profile, instead of a production run holding later at its database gate.
func TestReviewedDatabaseProfileMatchesDeclaredClusters(t *testing.T) {
	declared := declaredDatabases(t, "../../k8s")
	if len(declared) == 0 {
		t.Fatal("no declared database was read")
	}
	for key, manifest := range declared {
		profile, known := hostDatabases[key]
		if !known {
			t.Errorf("declared database %s is missing from the reviewed profile", key)
			continue
		}
		instances := value(manifest, "spec", "instances")
		if want := reviewedMembers(manifest, key, profile.instances); instances != want {
			t.Errorf("database %s declares %v members, outside every reviewed state (%v)", key, instances, want)
		}
	}
	for key := range hostDatabases {
		if _, ok := declared[key]; !ok && !tenantDeclaredDatabases[key] {
			t.Errorf("reviewed database %s is not declared", key)
		}
	}
}

// TestDatabaseGateAcceptsOnlyReviewedMemberStates checks that the health gate
// admits a V2 standby transition, the streaming standby stage and a documented
// reduction, and refuses a lookalike of each.
func TestDatabaseGateAcceptsOnlyReviewedMemberStates(t *testing.T) {
	v2 := func(size string) object {
		return object{"storageClass": "longhorn-v2", "size": size, "resizeInUseVolumes": false}
	}
	reviewed := map[int]object{
		1: {"instances": float64(4), "storage": v2("5Gi")},
		3: {"instances": float64(3), "imageName": "ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie", "storage": v2("5Gi")},
		6: {"instances": float64(1)},
	}
	lookalikes := map[string]struct {
		index int
		spec  object
	}{
		"transition on another template":   {1, object{"instances": float64(4), "storage": v2("6Gi")}},
		"streaming stage on another image": {3, object{"instances": float64(3), "imageName": "ghcr.io/cloudnative-pg/postgresql:18.8-system-trixie", "storage": v2("5Gi")}},
		"undocumented reduction":           {5, object{"instances": float64(1)}},
		"reduced database grown":           {6, object{"instances": float64(3)}},
	}
	apply := func(f *hostRebootFixture, index int, spec object) {
		f.databases[index]["spec"] = spec
		valueObject(f.databases[index], "status")["readyInstances"] = spec["instances"]
	}
	f, h := hostRebootAPI(t)
	for index, spec := range reviewed {
		apply(f, index, spec)
	}
	if _, err := h.databases(context.Background(), nil); err != nil {
		t.Fatal("a reviewed database state was refused", err)
	}
	for name, lookalike := range lookalikes {
		f, h := hostRebootAPI(t)
		for index, spec := range reviewed {
			apply(f, index, spec)
		}
		apply(f, lookalike.index, lookalike.spec)
		if _, err := h.databases(context.Background(), nil); !errors.Is(err, errHostDatabaseRoster) {
			t.Fatal("the gate admitted a lookalike:", name, err)
		}
	}
}

// TestDeclaredDatabasesReadEveryDocumentOfAStream checks that a Cluster after a
// commented separator still reaches the roster check.
func TestDeclaredDatabasesReadEveryDocumentOfAStream(t *testing.T) {
	root := t.TempDir()
	manifest := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n" +
		"--- # database\napiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata:\n  name: hidden-db\n  namespace: hidden\nspec:\n  instances: 2\n"
	if err := os.WriteFile(filepath.Join(root, "cluster.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	declared := declaredDatabases(t, root)
	if value(declared["hidden/hidden-db"], "spec", "instances") != float64(2) || len(declared) != 1 {
		t.Fatal("a Cluster after a commented separator was not read", declared)
	}
}
