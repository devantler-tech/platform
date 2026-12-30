package main

import (
	"os"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	"go.yaml.in/yaml/v2"
)

type cloudMode struct{}

func (cloudMode) String() string        { return "cloud" }
func (cloudMode) RequiresInstall() bool { return false }
func (cloudMode) InContainer() bool     { return false }

// patchedDiskLayout lays the patches over the workers' disk settings with Talos' own
// code and validates the result, like KSail does before it plans a cluster update.
func patchedDiskLayout(t *testing.T, patches ...string) config.Config {
	t.Helper()
	base := "---\n"
	for _, file := range []string{
		"cluster/encrypt-ephemeral-volume", "cluster/encrypt-state-volume",
	} {
		base += readTalosPatch(t, file) + "\n---\n"
	}
	layout, err := configloader.NewFromBytes([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	loaded := []configpatcher.Patch{}
	for _, source := range append([]string{
		readTalosPatch(t, "workers/reserve-ephemeral-space"),
		readTalosPatch(t, "workers/reserve-longhorn-data"),
	}, patches...) {
		patch, err := configpatcher.LoadPatch([]byte(source))
		if err != nil {
			t.Fatal(err)
		}
		loaded = append(loaded, patch)
	}
	patched, err := configpatcher.Apply(configpatcher.WithConfig(layout), loaded)
	if err != nil {
		t.Fatal(err)
	}
	// A server reads the written settings, so read them back as it does.
	written, err := patched.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	result, err := configloader.NewFromBytes(written)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.ValidateAsClient(cloudMode{}); err != nil {
		t.Fatalf("Talos refuses these settings: %v", err)
	}
	return result
}

func readTalosPatch(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile("../../talos/" + name + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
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

// KSail refuses the whole cluster update when Talos refuses the settings of one pool.
func TestTalosAcceptsEveryPool(t *testing.T) {
	for name, patches := range productionPoolPatches(t) {
		t.Run(name, func(t *testing.T) { patchedDiskLayout(t, patches...) })
	}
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

// KSail rebuilds a server's settings from Git. What Git declares for the servers with an
// extra disk must be what the protected operation applied there, apart from the selector.
func TestGitKeepsTheExtraDisk(t *testing.T) {
	const applied = `disk.size == 57u * GiB`
	pools := productionPoolPatches(t)
	for name, patches := range pools {
		declared := rawDiskLayouts(patchedDiskLayout(t, patches...))
		attached, found := declared["longhorn-attached"]
		if want := name == "autoscale-longhorn-v1"; found != want {
			t.Fatalf("pool %s declares the extra disk: %t, want %t", name, found, want)
		}
		if !found {
			continue
		}
		running := rawDiskLayouts(patchedDiskLayout(t, attachedEncryptedVolumePatch(applied)))["longhorn-attached"]
		if running.Provisioning().MinSize() != attached.Provisioning().MinSize() ||
			running.Provisioning().MaxSize() != attached.Provisioning().MaxSize() ||
			running.Provisioning().Grow() != attached.Provisioning().Grow() {
			t.Error("the declared extra disk differs from the one on the servers")
		}
		want, got := running.Encryption(), attached.Encryption()
		if got.Provider() != want.Provider() || len(got.Keys()) != 1 || len(want.Keys()) != 1 ||
			got.Keys()[0].NodeID() == nil || got.Keys()[0].Slot() != want.Keys()[0].Slot() ||
			!got.Keys()[0].LockToSTATE() || !want.Keys()[0].LockToSTATE() {
			t.Error("the declared extra disk is encrypted in another way than on the servers")
		}
		selector, ok := attached.Provisioning().DiskSelector().Get()
		if !ok || selector.String() != declaredAttachedDiskSelector {
			t.Errorf("the declared extra disk may be created on another disk: %q", selector.String())
		}
	}
}

func TestStorageServersKeepTheirPartitions(t *testing.T) {
	pools := productionPoolPatches(t)
	for _, tc := range []struct {
		pool, volume string
		want         uint64
	}{
		{"autoscale-longhorn-v1", "longhorn", stagingRawDiskGiB},
		{"autoscale-longhorn-v2", "longhorn", permanentRawDiskGiB},
		{"autoscale-longhorn-v2", "longhorn-stage", stagingRawDiskGiB},
	} {
		volume, found := rawDiskLayouts(patchedDiskLayout(t, pools[tc.pool]...))[tc.volume]
		if !found {
			t.Fatalf("%s lost %s", tc.pool, tc.volume)
		}
		provisioning := volume.Provisioning()
		if provisioning.MinSize().ValueOrZero() != tc.want<<30 || provisioning.MaxSize().ValueOrZero() != tc.want<<30 {
			t.Errorf("%s changes the size of %s", tc.pool, tc.volume)
		}
		if key := volume.Encryption(); key == nil || key.Provider().String() != "luks2" {
			t.Errorf("%s no longer encrypts %s", tc.pool, tc.volume)
		}
	}
}

// The recovery of a retained worker opens the original partition with its fixed size,
// whatever size a new worker gets. The preparation has removed the volume before that.
func TestRetainedRecoveryKeepsTheOriginalSize(t *testing.T) {
	patch, err := os.ReadFile("retained-longhorn-layout.yaml")
	if err != nil {
		t.Fatal(err)
	}
	recovered, found := rawDiskLayouts(patchedDiskLayout(t, closeRetainedRawConfig, string(patch)))["longhorn"]
	if !found || recovered.Encryption() == nil || recovered.Encryption().Provider().String() != "luks2" {
		t.Fatal("the recovery does not open the original encrypted partition")
	}
	volume := recovered.Provisioning()
	if volume.MinSize().ValueOrZero() != permanentRawDiskGiB<<30 || volume.MaxSize().ValueOrZero() != permanentRawDiskGiB<<30 {
		t.Error("the original partition would be opened with another size")
	}
}
