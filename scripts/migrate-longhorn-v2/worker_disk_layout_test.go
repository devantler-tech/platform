package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	"go.yaml.in/yaml/v2"
)

// patchedDiskLayout lays the patches over the workers' disk settings like Talos does:
// a document with the same kind and name is merged, any other is added.
func patchedDiskLayout(t *testing.T, patches ...string) config.Config {
	t.Helper()
	var base []string
	for _, name := range []string{"reserve-ephemeral-space", "reserve-longhorn-data"} {
		content, err := os.ReadFile("../../talos/workers/" + name + ".yaml")
		if err != nil {
			t.Fatal(err)
		}
		base = append(base, string(content))
	}
	var order []string
	documents := map[string]map[interface{}]interface{}{}
	for _, source := range append(base, patches...) {
		for _, text := range strings.Split(source, "---\n") {
			document := map[interface{}]interface{}{}
			if err := yaml.Unmarshal([]byte(text), &document); err != nil {
				t.Fatal(err)
			}
			if len(document) == 0 {
				continue
			}
			id := document["kind"].(string) + "/" + document["name"].(string)
			if documents[id] == nil {
				order = append(order, id)
				documents[id] = map[interface{}]interface{}{}
			}
			mergeDiskSettings(documents[id], document)
		}
	}
	merged := ""
	for _, id := range order {
		content, err := yaml.Marshal(documents[id])
		if err != nil {
			t.Fatal(err)
		}
		merged += "---\n" + string(content)
	}
	layout, err := configloader.NewFromBytes([]byte(merged))
	if err != nil {
		t.Fatal(err)
	}
	return layout
}

func mergeDiskSettings(target, patch map[interface{}]interface{}) {
	for key, value := range patch {
		nested, isMap := value.(map[interface{}]interface{})
		existing, wasMap := target[key].(map[interface{}]interface{})
		if isMap && wasMap {
			mergeDiskSettings(existing, nested)
			continue
		}
		target[key] = value
	}
}

func productionPoolPatches(t *testing.T) map[string][]string {
	t.Helper()
	content, err := os.ReadFile("../../ksail.prod.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var production struct {
		Spec struct {
			Cluster struct {
				Autoscaler struct {
					Node struct {
						Pools []struct {
							Name         string   `yaml:"name"`
							TalosPatches []string `yaml:"talosPatches"`
						} `yaml:"pools"`
					} `yaml:"node"`
				} `yaml:"autoscaler"`
			} `yaml:"cluster"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(content, &production); err != nil {
		t.Fatal(err)
	}
	pools := map[string][]string{}
	for _, pool := range production.Spec.Cluster.Autoscaler.Node.Pools {
		pools[pool.Name] = pool.TalosPatches
	}
	return pools
}

func rawDiskLayouts(layout config.Config) map[string]config.RawVolumeConfig {
	volumes := map[string]config.RawVolumeConfig{}
	for _, volume := range layout.RawVolumeConfigs() {
		volumes[volume.Name()] = volume
	}
	return volumes
}

// A new worker's system disk must hold the programs and the Longhorn copies on every
// server type we use or want to return to.
func TestNewWorkersSplitTheirDisk(t *testing.T) {
	pools := productionPoolPatches(t)
	for _, tc := range []struct {
		name                       string
		patches                    []string
		diskGiB                    uint64
		wantPrograms, wantLonghorn uint64
	}{
		{"cx43", nil, 147, 44, 102},
		{"cx53", nil, 296, 88, 207},
		{"cpx62", nil, 594, 178, 415},
		{"autoscaled cx43", pools["autoscale-cx43"], 147, 44, 102},
		{"autoscaled cx53", pools["autoscale-cx53"], 296, 192, 104},
		{"runner", pools["autoscale-arc-runners"], 296, 192, 104},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout := patchedDiskLayout(t, tc.patches...)
			volume, found := layout.Volumes().ByName("EPHEMERAL")
			if !found {
				t.Fatal("the program partition is missing")
			}
			programs := volume.Provisioning()
			spec := block.PartitionSpec{
				MaxSize:         programs.MaxSize().ValueOrZero(),
				RelativeMaxSize: programs.RelativeMaxSize().ValueOrZero(),
				NegativeMaxSize: programs.MaxSizeNegative(),
			}
			size, err := spec.ResolveMaxSize(tc.diskGiB << 30)
			if err != nil {
				t.Fatal(err)
			}
			longhorn := rawDiskLayouts(layout)["longhorn"].Provisioning()
			left := tc.diskGiB<<30 - size
			if size>>30 != tc.wantPrograms || left>>30 != tc.wantLonghorn {
				t.Errorf("programs get %d GiB and Longhorn %d GiB", size>>30, left>>30)
			}
			if size < programs.MinSize().ValueOrZero() || left < longhorn.MinSize().ValueOrZero() {
				t.Errorf("a partition is below its minimum: %d and %d GiB", size>>30, left>>30)
			}
			if longhorn.MaxSize().ValueOrZero() != 0 {
				t.Error("the Longhorn partition does not take the rest of the disk")
			}
		})
	}
}

// The old storage servers hold data on a disk that Git no longer declares. KSail leaves a
// server alone only when its pool is gone and autoscalerNodePoolNames still lists the name.
// That list replaces the one KSail derives from the pools, so it must name every pool.
func TestKSailLeavesTheOldStorageServersAlone(t *testing.T) {
	content, err := os.ReadFile("../../ksail.prod.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var production struct {
		Spec struct {
			Provider struct {
				Hetzner struct {
					Names []string `yaml:"autoscalerNodePoolNames"`
				} `yaml:"hetzner"`
			} `yaml:"provider"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(content, &production); err != nil {
		t.Fatal(err)
	}
	names, pools := production.Spec.Provider.Hetzner.Names, productionPoolPatches(t)
	for _, old := range []string{"autoscale-longhorn-v1", "autoscale-longhorn-v2"} {
		if _, declared := pools[old]; declared || !slices.Contains(names, old) {
			t.Errorf("KSail would change or report the servers of %s", old)
		}
	}
	for name := range pools {
		if !slices.Contains(names, name) {
			t.Errorf("the list lacks the pool %s", name)
		}
	}
}

// The recovery of a retained worker opens the original partition with its fixed size,
// whatever size a new worker gets.
func TestRetainedRecoveryKeepsTheOriginalSize(t *testing.T) {
	patch, err := os.ReadFile("retained-longhorn-layout.yaml")
	if err != nil {
		t.Fatal(err)
	}
	volume := rawDiskLayouts(patchedDiskLayout(t, string(patch)))["longhorn"].Provisioning()
	if volume.MinSize().ValueOrZero() != permanentRawDiskGiB<<30 || volume.MaxSize().ValueOrZero() != permanentRawDiskGiB<<30 {
		t.Error("the original partition would be opened with another size")
	}
}
