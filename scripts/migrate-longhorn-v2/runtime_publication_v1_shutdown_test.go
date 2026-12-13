package main

import (
	"strings"
	"testing"
)

func TestRuntimePublicationV1ShutdownIsOnlyAnExplicitSettingChange(t *testing.T) {
	const before = `spec:
  values:
    defaultSettings: {v1DataEngine: true, v2DataEngine: true}
    persistence: {defaultClass: false}
`
	after := strings.Replace(before, "v1DataEngine: true", "v1DataEngine: false", 1)
	if !runtimePublicationV1ShutdownChange([]byte(before), []byte(after)) {
		t.Fatal("the isolated Longhorn Helm setting change was not accepted")
	}
	for _, invalid := range []string{
		before,
		strings.Replace(after, "v2DataEngine: true", "v2DataEngine: false", 1),
		strings.Replace(after, "defaultClass: false", "defaultClass: true", 1),
		strings.Replace(after, "v1DataEngine: false", "v1DataEngine: 'false'", 1),
		after + "---\nkind: ConfigMap\n",
	} {
		if runtimePublicationV1ShutdownChange([]byte(before), []byte(invalid)) {
			t.Fatalf("the production change included more than the V1 setting: %s", invalid)
		}
	}
}

func TestRuntimeStockV2ShutdownRequiresNoLegacyStorageAndIdleV1Managers(t *testing.T) {
	native := func(kind, name, uid, engine string) object {
		return object{
			"kind": kind, "apiVersion": "longhorn.io/v1beta2",
			"metadata": object{"name": name, "namespace": "longhorn-system", "uid": uid, "resourceVersion": "1"},
			"spec":     object{"dataEngine": engine},
		}
	}
	for _, scenario := range []struct {
		name        string
		change      func(*runtimeV2OnlyStorage)
		allowV1     bool
		wantSuccess bool
	}{
		{name: "first transition", allowV1: true, wantSuccess: true},
		{name: "previous setting still on"},
		{name: "legacy manager still present after disable", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			s.v1Setting["value"] = "false"
		}},
		{name: "settled stock release", allowV1: true, wantSuccess: true, change: func(s *runtimeV2OnlyStorage) {
			s.v1Setting["value"] = "false"
			s.managers = s.managers[:1]
		}},
		{name: "detached V1 volume", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.volumes[0], "spec")["dataEngine"] = "v1"
			s.volumes[0]["status"] = object{"state": "detached"}
		}},
		{name: "retained direct CSI PV", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.pvs[0], "spec", "csi")["driver"] = "csi.hetzner.cloud"
		}},
		{name: "untyped V1 process", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.managers[1], "status")["instances"] = object{"engine": object{}}
		}},
		{name: "V1 backing image", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.managers[1], "status")["backingImages"] = object{"source": object{}}
		}},
		{name: "unknown V1 manager state", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.managers[1], "status")["currentState"] = "unknown"
		}},
		{name: "incomplete replica inventory", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			s.replicas = nil
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			estate := runtimeV2OnlyStorage{
				v1Setting: native("Setting", "v1-data-engine", "a0100000-0000-0000-0000-000000000001", ""),
				v2Setting: native("Setting", "v2-data-engine", "a0100000-0000-0000-0000-000000000002", ""),
				volumes:   []object{native("Volume", "pvc-volume", "a0100000-0000-0000-0000-000000000003", "v2")},
				engines:   []object{native("Engine", "instance-engine", "a0100000-0000-0000-0000-000000000004", "v2")},
				replicas:  []object{native("Replica", "instance-replica", "a0100000-0000-0000-0000-000000000005", "v2")},
				managers: []object{
					native("InstanceManager", "instance-manager-v2", "a0100000-0000-0000-0000-000000000006", "v2"),
					native("InstanceManager", "instance-manager-idle-v1", "a0100000-0000-0000-0000-000000000007", "v1"),
				},
				pvs: []object{{
					"kind": "PersistentVolume", "apiVersion": "v1",
					"metadata": object{"name": "pvc-volume", "uid": "a0100000-0000-0000-0000-000000000008", "resourceVersion": "1"},
					"spec":     object{"csi": object{"driver": "driver.longhorn.io", "volumeHandle": "pvc-volume"}},
				}},
			}
			estate.v1Setting["value"] = "true"
			estate.v2Setting["value"] = "true"
			estate.managers[1]["status"] = object{"currentState": "running"}
			if scenario.change != nil {
				scenario.change(&estate)
			}
			digest, err := estate.epochWithIdleV1(scenario.allowV1)
			if (err == nil) != scenario.wantSuccess || (len(digest) == 64) != scenario.wantSuccess {
				t.Fatalf("unexpected stock V1 shutdown qualification: %q, %v", digest, err)
			}
		})
	}
}
