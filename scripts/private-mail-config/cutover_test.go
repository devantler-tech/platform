package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cutoverVolumes writes what earlier runs left. "-" means no file.
func cutoverVolumes(t *testing.T, source, target, generation, served, retired string) {
	t.Helper()
	for path, content := range map[string]string{
		filepath.Join(target, storeGenerationMarker): generation,
		filepath.Join(target, servedMarker):          served,
		filepath.Join(source, storeGenerationMarker): retired,
	} {
		if content != "-" {
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// What a later start does with what an earlier one left. Only a copy that no server
// served is ever discarded, and only for its own source.
func TestRerunKeepsDiscardsOrRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, generation, served, retired string
		noState, writable, held           bool
		want                              string
	}{
		{name: "first start", generation: "-", served: "-", retired: "-", want: "migrates"},
		{name: "ended while copying", generation: "migrating\n", served: "-", retired: "-", want: "migrates"},
		{name: "ended before the tool's state", generation: "migrating\n", served: "-", retired: "-", noState: true, want: "migrates"},
		{name: "finished, and the setup failed", generation: "1\n", served: "-", retired: "-", want: "migrates"},
		{name: "made on an empty volume", generation: "1\n", served: "-", retired: "-", noState: true, want: "refuses"},
		{name: "retired, and not yet marked as served", generation: "1\n", served: "-", retired: "retired\n", want: "keeps"},
		{name: "served", generation: "1\n", served: "1\n", retired: "retired\n", want: "keeps"},
		{name: "served, and gone back to the old one", generation: "1\n", served: "1\n", retired: "-", want: "refuses"},
		{name: "unfinished beside a retired source", generation: "migrating\n", served: "-", retired: "retired\n", want: "refuses"},
		{name: "nothing beside a retired source", generation: "-", served: "-", retired: "retired\n", want: "refuses"},
		{name: "unfinished and served", generation: "migrating\n", served: "1\n", retired: "-", want: "refuses"},
		{name: "served without a generation", generation: "-", served: "1\n", retired: "retired\n", want: "refuses"},
		{name: "another served mark", generation: "1\n", served: "2\n", retired: "retired\n", want: "refuses"},
		{name: "another generation", generation: "2\n", served: "-", retired: "-", want: "refuses"},
		{name: "an empty generation", generation: "", served: "-", retired: "-", want: "refuses"},
		{name: "an empty served mark", generation: "1\n", served: "", retired: "-", want: "refuses"},
		{name: "a source of 1.x", generation: "-", served: "-", retired: "1\n", want: "refuses"},
		{name: "a writable source", generation: "migrating\n", served: "-", retired: "-", writable: true, want: "refuses"},
		{name: "a source that is served", generation: "1\n", served: "-", retired: "-", held: true, want: "refuses"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := migratable(t)
			f.rerun = true
			cutoverVolumes(t, f.source, f.target, tc.generation, tc.served, tc.retired)
			if tc.generation != "-" {
				for _, dir := range []string{"data", migrationState} {
					if dir == migrationState && tc.noState {
						continue
					}
					if err := os.Mkdir(filepath.Join(f.target, dir), 0700); err != nil {
						t.Fatal(err)
					}
				}
				f.put(t, "target/data/left", "stale")
			}
			if err := os.Mkdir(filepath.Join(f.target, "lost+found"), 0700); err != nil {
				t.Fatal(err)
			}
			if tc.writable {
				f.put(t, "source/writable", "")
			}
			if tc.held {
				holdLock(t, filepath.Join(f.source, "data", "LOCK"))
			}
			source, target := volumeFiles(t, f.source), volumeFiles(t, f.target)
			v, err := readVolumes(f.source, f.target)
			if err == nil && v.adopted() {
				if keepAdopted(f.target, io.Discard) != 0 || tc.want != "keeps" {
					t.Fatalf("the copy was kept, want %s", tc.want)
				}
			} else {
				claimed, err := migrateStore(context.Background(), f.migration)
				if (err == nil && claimed) != (tc.want == "migrates") {
					t.Fatalf("migrated = %v (%v), want %s", claimed, err, tc.want)
				}
			}
			if tc.want == "migrates" {
				if marker, _ := markerIn(f.target, storeGenerationMarker); marker != storeGenerationV1 {
					t.Fatal("the copy is not finished")
				}
				if _, err := os.Lstat(filepath.Join(f.target, "data", "left")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("the discarded copy is still there")
				}
			} else if volumeFiles(t, f.target) != target {
				t.Fatal("the target changed")
			}
			if volumeFiles(t, f.source) != source {
				t.Fatal("the source changed")
			}
		})
	}
}

// Without the flag nothing is ever discarded.
func TestMigrationDiscardsOnlyOnRerun(t *testing.T) {
	f := migratable(t)
	cutoverVolumes(t, f.source, f.target, storeGenerationUnfinished, "-", "-")
	before := volumeFiles(t, f.target)
	if claimed, err := migrateStore(context.Background(), f.migration); claimed || err == nil || volumeFiles(t, f.target) != before {
		t.Fatal("an unfinished target was discarded without the flag")
	}
}

// The discard decides by itself, and a marker that is not a file of its own is none.
func TestDiscardRefusesARetiredSourceAndLinkedMarkers(t *testing.T) {
	f := migratable(t)
	cutoverVolumes(t, f.source, f.target, storeGenerationUnfinished, "-", storeGenerationRetired)
	if f.discard() == nil {
		t.Fatal("a target was discarded beside a retired source")
	}
	f = migratable(t)
	f.put(t, "elsewhere", storeGenerationUnfinished)
	if err := os.Symlink(filepath.Join(f.dir, "elsewhere"), filepath.Join(f.target, storeGenerationMarker)); err != nil {
		t.Fatal(err)
	}
	if f.discard() == nil {
		t.Fatal("a target with a linked marker was discarded")
	}
}

// A discard that ends early leaves a volume that only the next migration accepts.
func TestDiscardNeverLeavesAFinishedMarker(t *testing.T) {
	for stop := 1; stop <= 4; stop++ {
		f := migratable(t)
		cutoverVolumes(t, f.source, f.target, storeGenerationV1, "-", "-")
		if err := os.Mkdir(filepath.Join(f.target, migrationState), 0700); err != nil {
			t.Fatal(err)
		}
		f.put(t, "target/copied", "")
		if err := os.Mkdir(filepath.Join(f.target, "lost+found"), 0700); err != nil {
			t.Fatal(err)
		}
		f.rerun = true
		calls := 0
		f.disk.syncEntry = func(path string) error {
			if calls++; calls == stop {
				return errors.New("disk")
			}
			return syncDirectory(path)
		}
		result := f.discard()
		if _, err := os.Lstat(filepath.Join(f.target, "lost+found")); err != nil {
			t.Fatal("the file system's own directory was discarded")
		}
		// The second is the one that has everything else gone before the marker is.
		if marker, _ := markerIn(f.target, storeGenerationMarker); stop == 2 && (result == nil || marker != storeGenerationUnfinished) {
			t.Fatalf("the marker is %q before the rest is gone on the disk", marker)
		}
		marker, err := markerIn(f.target, storeGenerationMarker)
		if err != nil || marker == storeGenerationV1 || marker == "" && !emptyVolume(f.target) {
			t.Fatalf("stopped at %d: the marker is %q beside what is left", stop, marker)
		}
		f.disk = realDisk
		if claimed, err := migrateStore(context.Background(), f.migration); err != nil || !claimed {
			t.Fatalf("stopped at %d: the next migration was refused: %v", stop, err)
		}
	}
}

func TestRetirementMarksTheOldStoreFirst(t *testing.T) {
	for _, tc := range []struct {
		name, generation, served, retired string
		want                              bool
	}{
		{"finished copy", "1\n", "-", "-", true},
		{"ended between the marks", "1\n", "-", "retired\n", true},
		{"later start", "1\n", "1\n", "retired\n", true},
		{"unfinished copy", "migrating\n", "-", "-", false},
		{"no copy", "-", "-", "-", false},
		{"gone back to the old store", "1\n", "1\n", "-", false},
		{"a source of 1.x", "1\n", "-", "1\n", false},
		{"another served mark", "1\n", "2\n", "retired\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := migratable(t)
			cutoverVolumes(t, f.source, f.target, tc.generation, tc.served, tc.retired)
			before := volumeFiles(t, f.dir)
			err := retire(realDisk, f.source, f.target)
			if (err == nil) != tc.want {
				t.Fatalf("retired = %v, want %v", err == nil, tc.want)
			}
			if !tc.want && volumeFiles(t, f.dir) != before {
				t.Fatal("a refused retirement changed a volume")
			}
			if v, err := readVolumes(f.source, f.target); tc.want && (err != nil || !v.adopted() || v.served != storeGenerationV1) {
				t.Fatal("the copy is not adopted")
			}
		})
	}
	for stop := 1; stop <= 2; stop++ {
		f := migratable(t)
		cutoverVolumes(t, f.source, f.target, storeGenerationV1, "-", "-")
		calls := 0
		disk := realDisk
		disk.syncEntry = func(path string) error {
			if calls++; calls == stop {
				return errors.New("disk")
			}
			return syncDirectory(path)
		}
		if retire(disk, f.source, f.target) == nil {
			t.Fatal("a mark that may not be on the disk was accepted")
		}
		v, err := readVolumes(f.source, f.target)
		if err != nil || v.served != "" && v.retired == "" || !v.adopted() {
			t.Fatal("the copy was marked as served before its source was retired")
		}
		if retire(realDisk, f.source, f.target) != nil {
			t.Fatal("the next start could not finish the retirement")
		}
	}
	f := migratable(t)
	cutoverVolumes(t, f.source, f.target, storeGenerationV1, "-", "-")
	if err := os.RemoveAll(filepath.Join(f.source, "data")); err != nil {
		t.Fatal(err)
	}
	if retire(realDisk, f.source, f.target) == nil {
		t.Fatal("a source without a store was retired")
	}
}

// Both servers' setups refuse a retired store, whatever else asks for them.
func TestARetiredStoreStartsNoServer(t *testing.T) {
	for _, version := range []string{"", "0.16.27", "1.2.1"} {
		r, started := runtimeFixture(t, matchedTools(t, version))
		if err := os.WriteFile(filepath.Join(r.dataDir, storeGenerationMarker), []byte(storeGenerationRetired), 0600); err != nil {
			t.Fatal(err)
		}
		if startsServer(t, inputsFor(t, version), r, started) {
			t.Fatalf("%q started on a retired store", version)
		}
	}
}

// With the deployment's flag the 1.x setup never marks an empty volume.
func TestMigratedStoreIsRequired(t *testing.T) {
	for _, tc := range []struct {
		version, marker string
		store, want     bool
	}{
		{"1.2.1", "-", false, false},
		{"1.2.1", "1\n", false, false},
		{"1.2.1", "1\n", true, true},
		{"1.2.1", "migrating\n", true, false},
		{"0.16.27", "-", true, false},
	} {
		r, started := runtimeFixture(t, matchedTools(t, tc.version))
		r.names.migratedStore = true
		if tc.marker != "-" {
			if err := os.WriteFile(filepath.Join(r.dataDir, storeGenerationMarker), []byte(tc.marker), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if tc.store {
			if err := os.Mkdir(filepath.Join(r.dataDir, "data"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		if startsServer(t, inputsFor(t, tc.version), r, started) != tc.want {
			t.Fatalf("%s with %q and a store %v: started = %v", tc.version, tc.marker, tc.store, !tc.want)
		}
	}
}

// The deployment's flag, not the encrypted settings, selects the version.
func TestRuntimeVersionFlagOverridesTheSettings(t *testing.T) {
	for flagged, want := range map[string]bool{"": false, "1.2.1": true} {
		r, started := runtimeFixture(t, matchedTools(t, "1.2.1"))
		r.names.runtimeVersion.value = flagged
		if startsServer(t, inputsFor(t, "0.16.27"), r, started) != want {
			t.Fatalf("flag %q: started = %v", flagged, !want)
		}
	}
	for _, value := range []string{"", "1.2.2", "latest"} {
		if new(runtimeVersionOption).Set(value) == nil {
			t.Errorf("the version %q was accepted", value)
		}
	}
}

func TestCutoverCommandsRefuseOtherArguments(t *testing.T) {
	for _, args := range [][]string{{"retire"}, {"retire", "--source=/a"}, {"retire", "--source=a", "--target=/b"}, {"retire", "--source=/a", "--target=/b", "c"}} {
		var log bytes.Buffer
		if command(args, &log) != 2 || !strings.Contains(log.String(), "invalid arguments") {
			t.Errorf("%v: %s", args, log.String())
		}
	}
}

func TestOnly1xRegistersTheWebmail(t *testing.T) {
	want := `{"@type":"upsert","matchOn":["clientId"],"object":"OAuthClient","value":{"webmail":{"clientId":"bulwark","description":"Webmail","grantTypes":{"authorizationCode":true,"refreshToken":true},"redirectUris":{"https://webmail.DOMAIN/da/auth/callback":true,"https://webmail.DOMAIN/en/auth/callback":true},"scopes":{"calendars":true,"contacts":true,"files":true,"mail":true}}}}`
	for _, version := range []string{"", "0.16.27", "1.2.1"} {
		for _, host := range []string{"", "webmail." + fixture().Domain} {
			v := fixture()
			v.RuntimeVersion, v.webmailHostname = version, host
			plan, err := render(v)
			if err != nil {
				t.Fatal(err)
			}
			registered := strings.Contains(string(plan), strings.ReplaceAll(want, "DOMAIN", fixture().Domain))
			if registered != (version == "1.2.1" && host != "") || registered != strings.Contains(string(plan), "OAuthClient") {
				t.Errorf("%q with host %q: registered = %v", version, host, registered)
			}
		}
	}
	for _, host := range []string{"webmail.elsewhere.example", fixture().Domain} {
		v := fixture()
		v.RuntimeVersion, v.webmailHostname = "1.2.1", host
		if _, err := render(v); err == nil {
			t.Errorf("a webmail at %s was registered", host)
		}
	}
}

// A further redirect, scope or grant of the webmail is drift.
func TestWebmailRegistrationReadbackIsExact(t *testing.T) {
	for _, key := range []string{"redirectUris", "scopes", "grantTypes"} {
		want := map[string]any{key: map[string]any{"a": true}}
		if !policyMatches(want, map[string]any{key: map[string]any{"a": true}}, "") || policyMatches(want, map[string]any{key: map[string]any{"a": true, "b": true}}, "") {
			t.Errorf("%s is not compared exactly", key)
		}
	}
}

// The 0.16 setup never takes a migrated store, by this check alone too.
func TestMigratedStoreIsOnlyFor1x(t *testing.T) {
	dir := t.TempDir()
	cutoverVolumes(t, t.TempDir(), dir, storeGenerationV1, "-", "-")
	if err := os.Mkdir(filepath.Join(dir, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	for version, want := range map[string]bool{"0.16.27": false, "1.2.1": true} {
		profile, err := schemaFor(version)
		if err != nil || (verifyMigrated(dir, profile, true) == nil) != want {
			t.Errorf("%s: accepted = %v", version, !want)
		}
	}
}

func TestTheWebmailsHostReachesThePlan(t *testing.T) {
	var names deploymentNames
	f := flag.NewFlagSet("test", flag.ContinueOnError)
	names.register(f)
	if err := f.Parse([]string{"--webmail-hostname=webmail.example.test"}); err != nil {
		t.Fatal(err)
	}
	var v inputs
	if names.apply(&v); v.webmailHostname != "webmail.example.test" {
		t.Fatal("the flag is not applied")
	}
}
