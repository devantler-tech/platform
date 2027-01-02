package portaldatabase_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const tenantDir = "../../../k8s/bases/apps/tenants/business-site"
const databaseFile = "database-portal.yaml"

func readManifest(t *testing.T, name string, into any) {
	t.Helper()
	path := filepath.Join(tenantDir, name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(into); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		t.Fatalf("%s must contain a single YAML document (second decode: %v)", path, err)
	}
}

func TestPortalDatabaseIsIncludedInBusinessSite(t *testing.T) {
	var kustomization struct {
		Resources []string `yaml:"resources"`
	}
	readManifest(t, "kustomization.yaml", &kustomization)
	if !slices.Contains(kustomization.Resources, databaseFile) {
		t.Errorf("business-site/kustomization.yaml resources must include %s", databaseFile)
	}
}

func TestPortalDatabaseRetainsDataAndGrantsOnlyConnect(t *testing.T) {
	var database struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Metadata   struct {
			Name      string `yaml:"name"`
			Namespace string `yaml:"namespace"`
		} `yaml:"metadata"`
		Spec struct {
			Name                  string                         `yaml:"name"`
			Owner                 string                         `yaml:"owner"`
			Ensure                string                         `yaml:"ensure"`
			DatabaseReclaimPolicy string                         `yaml:"databaseReclaimPolicy"`
			Permissions           map[string][]map[string]string `yaml:"permissions"`
			Cluster               struct {
				Name string `yaml:"name"`
			} `yaml:"cluster"`
		} `yaml:"spec"`
	}
	readManifest(t, databaseFile, &database)
	if database.APIVersion != "postgresql.cnpg.io/v1" || database.Kind != "Database" {
		t.Errorf("%s must declare a postgresql.cnpg.io/v1 Database", databaseFile)
	}
	if database.Metadata.Name == "" {
		t.Errorf("%s must give the Database a metadata.name", databaseFile)
	}
	spec := database.Spec
	if database.Metadata.Namespace != "business-site" || spec.Cluster.Name != "business-site-portal-db" || spec.Name != "portal" {
		t.Errorf("%s must target the existing portal database on business-site/business-site-portal-db", databaseFile)
	}
	if spec.Owner != "portal_migrator" || spec.Ensure != "present" || spec.DatabaseReclaimPolicy != "retain" {
		t.Errorf("%s must keep portal_migrator as owner, ensure the database is present, and retain it on removal", databaseFile)
	}

	slices.SortFunc(spec.Permissions["connect"], func(a, b map[string]string) int {
		return strings.Compare(a["name"], b["name"])
	})
	want := map[string][]map[string]string{
		"connect": {
			{"name": "portal_customer_retention", "type": "grant"},
			{"name": "portal_web", "type": "grant"},
		},
	}
	if !reflect.DeepEqual(spec.Permissions, want) {
		t.Errorf("%s spec.permissions = %v, want exactly %v", databaseFile, spec.Permissions, want)
	}
}
