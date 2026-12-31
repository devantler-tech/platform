package main

import (
	"path/filepath"
	"testing"
)

// The deploy refuses a declaration that this check does not know. So what Git selects has to
// pass it, and not only the fixtures.
func TestTheDeclaredProductionStoragePassesTheDeployCheck(t *testing.T) {
	raw, err := inventoryExecuteCommand(t.Context(), "kubectl", "kustomize",
		filepath.Join("..", "..", "k8s", "providers", "hetzner", "infrastructure", "controllers"))
	if err != nil {
		t.Fatal("the production manifests do not render")
	}
	got, err := runtimePublicationCandidate(raw)
	if err != nil || got != runtimePlatformV2OnlyPublication {
		t.Fatalf("the deploy check answers %q, %v", got, err)
	}
}

func TestV1RecordsAreCountedInEveryList(t *testing.T) {
	item := func(engine string) object { return object{"spec": object{"dataEngine": engine}} }
	clean := func() runtimeV2OnlyStorage {
		one := []object{item("v2")}
		return runtimeV2OnlyStorage{volumes: one, engines: one, replicas: one, managers: one}
	}
	if got := clean().v1Records(); got != 0 {
		t.Fatalf("%d records counted in an estate without V1", got)
	}
	for name, add := range map[string]func(*runtimeV2OnlyStorage, object){
		"volume":           func(s *runtimeV2OnlyStorage, o object) { s.volumes = append([]object{o}, s.volumes...) },
		"engine":           func(s *runtimeV2OnlyStorage, o object) { s.engines = append([]object{o}, s.engines...) },
		"copy":             func(s *runtimeV2OnlyStorage, o object) { s.replicas = append([]object{o}, s.replicas...) },
		"instance manager": func(s *runtimeV2OnlyStorage, o object) { s.managers = append([]object{o}, s.managers...) },
	} {
		for _, engine := range []string{"v1", ""} {
			storage := clean()
			add(&storage, item(engine))
			if got := storage.v1Records(); got != 1 {
				t.Errorf("a stopped %s on %q counts as %d", name, engine, got)
			}
		}
	}
}
