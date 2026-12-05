package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestCreatePairedFixtureDatabasesBindsTheInstalledPair(t *testing.T) {
	k, hold, writes := fixtureDatabaseCreate(t, "")
	authority, err := k.createPairedFixtureDatabases(prepareRun, pairedFixtureTestImage, hold)
	want := pairedRestoreAuthority{
		NamespaceUID: hold.NamespaceUID,
		Policy:       hold.Policy,
		Portal:       pairedRestoreRevision{UID: "10000000-0000-4000-8000-000000000004", Generation: 1},
		Identity:     pairedRestoreRevision{UID: "10000000-0000-4000-8000-000000000005", Generation: 1},
	}
	if err != nil || authority != want || !slices.Equal(*writes, []string{"fixture-database-api", "portal-restore", "identity-restore"}) {
		t.Fatalf("restore pair was not prepared: %+v, %v, %v", authority, err, *writes)
	}
}

func TestCreatePairedFixtureDatabasesRefusesForeignResourcesAndDrift(t *testing.T) {
	for _, test := range []struct {
		fault  string
		writes int
	}{
		{"existing destination", 0},
		{"changed connectivity", 1},
		{"changed bootstrap", 2},
		{"elevated portal role", 2},
		{"portal role granted membership", 2},
		{"hold drift after first database", 2},
		{"different database revision", 3},
		{"portal changed while identity initialized", 3},
		{"database never ready", 3},
	} {
		t.Run(test.fault, func(t *testing.T) {
			k, hold, writes := fixtureDatabaseCreate(t, test.fault)
			authority, err := k.createPairedFixtureDatabases(prepareRun, pairedFixtureTestImage, hold)
			if authority != (pairedRestoreAuthority{}) || !errors.Is(err, errRefused) || len(*writes) != test.writes {
				t.Fatalf("unexpected preparation result: %+v, %v, %v", authority, err, *writes)
			}
		})
	}
}

func fixtureDatabaseCreate(t *testing.T, fault string) (client, pairedFixtureHold, *[]string) {
	t.Helper()
	base, hold := fixtureDatabaseHold(t, "")
	k := base
	var written []string
	stored := map[string]object{}
	ids := map[string]string{
		"fixture-database-api": "10000000-0000-4000-8000-000000000003",
		"portal-restore":       "10000000-0000-4000-8000-000000000004",
		"identity-restore":     "10000000-0000-4000-8000-000000000005",
	}
	k.command = func(ctx context.Context, args []string, input []byte) ([]byte, error) {
		suffix := args[3:]
		if slices.Equal(suffix, []string{"create", "-f", "-", "-o", "json"}) {
			var o object
			if json.Unmarshal(input, &o) != nil {
				t.Fatal("invalid fixture resource")
			}
			name := str(o, "metadata", "name")
			if ids[name] == "" || stored[name] != nil {
				t.Fatalf("unexpected create: %s", name)
			}
			written = append(written, name)
			meta := o["metadata"].(object)
			meta["uid"], meta["generation"] = ids[name], 1
			if name == "portal-restore" && fault == "changed bootstrap" {
				o["spec"].(object)["externalClusters"] = []any{object{"name": "outside"}}
			}
			if name == "portal-restore" {
				role := value(o, "spec", "managed", "roles").([]any)[0].(object)
				switch fault {
				case "":
					role["superuser"], role["inRoles"] = false, []any{}
				case "elevated portal role":
					role["superuser"] = true
				case "portal role granted membership":
					role["inRoles"] = []any{"pg_read_all_data"}
				}
			}
			stored[name] = o
			return json.Marshal(o)
		}
		if len(suffix) >= 5 && suffix[0] == "--namespace" {
			name := suffix[4]
			switch suffix[2] {
			case "wait":
				if len(written) != 3 || fault == "database never ready" {
					return nil, errRefused
				}
				name = strings.TrimPrefix(name, "cluster.postgresql.cnpg.io/")
				if stored[name] == nil || suffix[3] != "--for=condition=Ready" {
					t.Fatal("wait did not target a created database")
				}
				stored[name]["status"] = object{
					"conditions":     []any{object{"type": "Ready", "status": "True"}},
					"readyInstances": 1,
				}
				if fault == "different database revision" {
					stored[name]["metadata"].(object)["generation"] = 2
				}
				if fault == "portal changed while identity initialized" && name == "identity-restore" {
					stored["portal-restore"]["metadata"].(object)["generation"] = 2
				}
				return nil, nil
			case "get":
				if name == isolationPolicy && fault == "hold drift after first database" && len(written) == 2 {
					return nil, errRefused
				}
				if ids[name] != "" {
					o := stored[name]
					if o == nil {
						if name == "identity-restore" && fault == "existing destination" {
							return []byte(`{"metadata":{"name":"identity-restore"}}`), nil
						}
						return nil, nil
					}
					if name == "fixture-database-api" && fault == "changed connectivity" {
						o["spec"].(object)["egress"] = []any{}
					}
					return json.Marshal(o)
				}
			}
		}
		return base.command(ctx, args, input)
	}
	return k, hold, &written
}
