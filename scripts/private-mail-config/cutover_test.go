package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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
		{name: "retired, and not yet marked as served", generation: "1\n", served: "-", retired: "retired claim-a\n", want: "keeps"},
		{name: "served", generation: "1\n", served: "1\n", retired: "retired claim-a\n", want: "keeps"},
		{name: "retired by another attempt", generation: "1\n", served: "-", retired: "retired claim-b\n", want: "refuses"},
		{name: "served, and retired by another attempt", generation: "1\n", served: "1\n", retired: "retired claim-b\n", want: "refuses"},
		{name: "served, and gone back to the old one", generation: "1\n", served: "1\n", retired: "-", want: "refuses"},
		{name: "unfinished beside a retired source", generation: "migrating\n", served: "-", retired: "retired claim-a\n", want: "refuses"},
		{name: "nothing beside a retired source", generation: "-", served: "-", retired: "retired claim-a\n", want: "refuses"},
		{name: "unfinished and served", generation: "migrating\n", served: "1\n", retired: "-", want: "refuses"},
		{name: "served without a generation", generation: "-", served: "1\n", retired: "retired claim-a\n", want: "refuses"},
		{name: "another served mark", generation: "1\n", served: "2\n", retired: "retired claim-a\n", want: "refuses"},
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
				putStore(t, f.target)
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
			if err == nil && v.adopted("claim-a") {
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
	cutoverVolumes(t, f.source, f.target, storeGenerationUnfinished, "-", retiredMark("claim-a"))
	if f.discard() == nil {
		t.Fatal("a target was discarded beside a retired source")
	}
	f = migratable(t)
	f.put(t, "elsewhere", storeGenerationUnfinished)
	if err := os.Symlink("../elsewhere", filepath.Join(f.target, storeGenerationMarker)); err != nil {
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
		{"ended between the marks", "1\n", "-", "retired claim-a\n", true},
		{"later start", "1\n", "1\n", "retired claim-a\n", true},
		{"unfinished copy", "migrating\n", "-", "-", false},
		{"no copy", "-", "-", "-", false},
		{"gone back to the old store", "1\n", "1\n", "-", false},
		{"retired by another attempt", "1\n", "-", "retired claim-b\n", false},
		{"a source of 1.x", "1\n", "-", "1\n", false},
		{"another served mark", "1\n", "2\n", "retired claim-a\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := migratable(t)
			cutoverVolumes(t, f.source, f.target, tc.generation, tc.served, tc.retired)
			finishedCopy(t, f.target)
			before := volumeFiles(t, f.dir)
			err := retire(realDisk, f.source, f.target, "claim-a")
			if (err == nil) != tc.want {
				t.Fatalf("retired = %v, want %v", err == nil, tc.want)
			}
			if !tc.want && volumeFiles(t, f.dir) != before {
				t.Fatal("a refused retirement changed a volume")
			}
			if v, err := readVolumes(f.source, f.target); tc.want && (err != nil || !v.adopted("claim-a") || v.served != storeGenerationV1) {
				t.Fatal("the copy is not adopted")
			}
		})
	}
	held := migratable(t)
	cutoverVolumes(t, held.source, held.target, storeGenerationV1, "-", "-")
	finishedCopy(t, held.target)
	holdLock(t, filepath.Join(held.source, "data", "LOCK"))
	if before := volumeFiles(t, held.dir); retire(realDisk, held.source, held.target, "claim-a") == nil || volumeFiles(t, held.dir) != before {
		t.Fatal("a store that a server holds open was retired")
	}
	for stop := 1; stop <= 2; stop++ {
		f := migratable(t)
		cutoverVolumes(t, f.source, f.target, storeGenerationV1, "-", "-")
		finishedCopy(t, f.target)
		calls := 0
		disk := realDisk
		disk.syncEntry = func(path string) error {
			if calls++; calls == stop {
				return errors.New("disk")
			}
			return syncDirectory(path)
		}
		if retire(disk, f.source, f.target, "claim-a") == nil {
			t.Fatal("a mark that may not be on the disk was accepted")
		}
		v, err := readVolumes(f.source, f.target)
		if err != nil || v.served != "" && v.retired == "" || !v.adopted("claim-a") {
			t.Fatal("the copy was marked as served before its source was retired")
		}
		if retire(realDisk, f.source, f.target, "claim-a") != nil {
			t.Fatal("the next start could not finish the retirement")
		}
	}
	f := migratable(t)
	cutoverVolumes(t, f.source, f.target, storeGenerationV1, "-", "-")
	finishedCopy(t, f.target)
	if err := os.RemoveAll(filepath.Join(f.source, "data")); err != nil {
		t.Fatal(err)
	}
	if retire(realDisk, f.source, f.target, "claim-a") == nil {
		t.Fatal("a source without a store was retired")
	}
}

// Both servers' setups refuse a retired store, whatever else asks for them.
func TestARetiredStoreStartsNoServer(t *testing.T) {
	for _, version := range []string{"", "0.16.27", "1.2.1", "1.3.2"} {
		r, started := runtimeFixture(t, matchedTools(t, version))
		if err := os.WriteFile(filepath.Join(r.dataDir, storeGenerationMarker), []byte(retiredMark("claim-a")), 0600); err != nil {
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
			finishedCopy(t, r.dataDir)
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
	for _, args := range [][]string{{"retire"}, {"retire", "--source=/a"}, {"retire", "--source=a", "--target=/b"}, {"retire", "--source=/a", "--target=/b"}, {"retire", "--source=/a", "--target=/b", "--attempt="}, {"retire", "--source=/a", "--target=/b", "--attempt=a b"}, {"retire", "--source=/a", "--target=/b", "--attempt=a", "c"},
		{"migrate", "--source=/a", "--target=/b", "--rerun"}, {"migrate", "--source=/a", "--target=/b", "--attempt=a"}} {
		var log bytes.Buffer
		if command(args, &log) != 2 || !strings.Contains(log.String(), "invalid arguments") {
			t.Errorf("%v: %s", args, log.String())
		}
	}
}

func TestOnly1xRegistersTheWebmail(t *testing.T) {
	want := `{"@type":"upsert","matchOn":["clientId"],"object":"OAuthClient","value":{"webmail":{"clientId":"bulwark","description":"Webmail","expiresAt":null,"grantTypes":{"authorizationCode":true,"refreshToken":true},"postLogoutRedirectUris":{},"redirectUris":{REDIRECTS},"scopes":{"calendars":true,"contacts":true,"files":true,"mail":true},"secret":null}}}`
	var redirects []string
	for _, language := range strings.Fields("ar ca cs da de el en es et fa fr he hu it ja ko lv mn nb nl nn pl pt ro ru sk sl sv th tr uk vi zh-TW zh") {
		redirects = append(redirects, `"https://webmail.DOMAIN/`+language+`/auth/callback":true`)
	}
	want = strings.Replace(want, "REDIRECTS", strings.Join(redirects, ","), 1)
	for _, version := range []string{"", "0.16.27", "1.2.1", "1.3.2"} {
		for _, host := range []string{"", "webmail." + fixture().Domain} {
			v := fixture()
			v.RuntimeVersion, v.webmailHostname = version, host
			plan, err := render(v)
			if err != nil {
				t.Fatal(err)
			}
			registered := strings.Contains(string(plan), strings.ReplaceAll(want, "DOMAIN", fixture().Domain))
			if registered != (version >= "1" && host != "") || registered != strings.Contains(string(plan), "OAuthClient") {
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
	for _, key := range []string{"redirectUris", "postLogoutRedirectUris", "scopes", "grantTypes"} {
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
	finishedCopy(t, dir)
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

// An earlier run ended between its rename and its sync. The next one has that mark on
// the disk before the copy may be served, and writes nothing if it cannot.
func TestALaterRetirementSyncsTheEarlierMarkFirst(t *testing.T) {
	for _, served := range []string{"-", storeGenerationV1} {
		for _, fails := range []bool{false, true} {
			f := migratable(t)
			cutoverVolumes(t, f.source, f.target, storeGenerationV1, served, retiredMark("claim-a"))
			finishedCopy(t, f.target)
			before := volumeFiles(t, f.target)
			var synced []string
			disk := realDisk
			disk.syncEntry = func(path string) error {
				if path == f.source && volumeFiles(t, f.target) != before {
					t.Fatal("the copy was marked as served before its source's mark was on the disk")
				}
				synced = append(synced, path)
				if fails {
					return errors.New("disk")
				}
				return syncDirectory(path)
			}
			err := retire(disk, f.source, f.target, "claim-a")
			if (err != nil) != fails || len(synced) == 0 || synced[0] != f.source || !fails && synced[len(synced)-1] != f.target || fails && volumeFiles(t, f.target) != before {
				t.Fatalf("served %q, failing %v: %v after syncing %v", served, fails, err, synced)
			}
		}
	}
}

// Another version of the webmail can send another callback.
func TestTheRegisteredLanguagesAreTheDeployedWebmails(t *testing.T) {
	manifest, err := os.ReadFile("../../k8s/providers/hetzner/apps/bulwark/deployment.yaml")
	if err != nil || !strings.Contains(string(manifest), "image: ghcr.io/bulwarkmail/webmail:1.26.3@sha256:2c6407a40c4a0413a7d1007978382c4076c4dba6f43d32a9a3f8b37b5eaeaf59") {
		t.Fatal("compare webmailLanguages with i18n/routing.ts of the deployed version")
	}
	for _, build := range []string{"NEXT_PUBLIC_BASE_PATH", "POST_LOGOUT"} {
		if strings.Contains(string(manifest), build) {
			t.Fatalf("%s changes what the webmail sends", build)
		}
	}
}

// As a 1.2.1 server answers: without a secret, and with one that it masks.
func TestTheReadbackNoticesWhatWidensTheWebmailsRegistration(t *testing.T) {
	plan := webmailRegistration("webmail.example.test")[0]
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var op operation
	if err := json.Unmarshal(data, &op); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		change func(map[string]any)
		want   bool
	}{
		"as declared":         {func(map[string]any) {}, true},
		"a secret":            {func(c map[string]any) { c["secret"] = "****" }, false},
		"an expiry":           {func(c map[string]any) { c["expiresAt"] = "2027-01-01T00:00:00Z" }, false},
		"no expiry stated":    {func(c map[string]any) { delete(c, "expiresAt") }, false},
		"a sign-out redirect": {func(c map[string]any) { c["postLogoutRedirectUris"] = map[string]any{"https://a/": true} }, false},
		"another client":      {func(c map[string]any) { c["clientId"] = "other" }, false},
		"a lost language": {func(c map[string]any) {
			delete(c["redirectUris"].(map[string]any), "https://webmail.example.test/zh-TW/auth/callback")
		}, false},
	} {
		var stored map[string]any
		if err := json.Unmarshal(data, &stored); err != nil {
			t.Fatal(err)
		}
		client := stored["value"].(map[string]any)["webmail"].(map[string]any)
		delete(client, "secret")
		client["id"] = "b"
		tc.change(client)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			answer := []any{"x:OAuthClient/query", map[string]any{"ids": []string{"b"}, "total": 1, "position": 0}, "verify"}
			if strings.Contains(string(body), "x:OAuthClient/get") {
				answer = []any{"x:OAuthClient/get", map[string]any{"list": []any{client}, "notFound": []any{}}, "verify"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{answer}})
		}))
		m := management{client: server.Client(), url: server.URL, password: "x"}
		if err := m.verifyOperation(t.Context(), op, map[string]string{}); (err == nil) != tc.want {
			t.Errorf("%s: matches = %v, want %v", name, err == nil, tc.want)
		}
		server.Close()
	}
}

// finishedCopy is what a finished migration leaves beside its marker.
func finishedCopy(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"data", migrationState} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	putStore(t, dir)
}

// putStore is the file by which RocksDB knows a store.
func putStore(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "data", "CURRENT"), []byte("MANIFEST-000001\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

// incomplete is what a restore that ended early, or a hand, may leave of a store.
var incomplete = map[string]func(data string) error{
	"an empty directory": func(data string) error { return errors.Join(os.RemoveAll(data), os.Mkdir(data, 0700)) },
	"some files, no CURRENT": func(data string) error {
		return errors.Join(os.Remove(filepath.Join(data, "CURRENT")), os.WriteFile(filepath.Join(data, "MANIFEST-000001"), []byte("x"), 0600))
	},
	"an empty CURRENT": func(data string) error { return os.Truncate(filepath.Join(data, "CURRENT"), 0) },
	"a linked CURRENT": func(data string) error {
		return errors.Join(os.Rename(filepath.Join(data, "CURRENT"), filepath.Join(data, "other")), os.Symlink("other", filepath.Join(data, "CURRENT")))
	},
	"a directory CURRENT": func(data string) error {
		return errors.Join(os.Remove(filepath.Join(data, "CURRENT")), os.MkdirAll(filepath.Join(data, "CURRENT", "x"), 0700))
	},
	"a linked directory": func(data string) error {
		return errors.Join(os.Rename(data, data+"-elsewhere"), os.Symlink("data-elsewhere", data))
	},
}

// Every step refuses a store that a server would replace by an empty one, and changes
// nothing: before and after the retirement, with the migration's record and without.
func TestAnIncompleteStoreIsNotServed(t *testing.T) {
	for name, damage := range incomplete {
		for _, served := range []string{"-", storeGenerationV1} {
			f := migratable(t)
			f.rerun = true
			retired := "-"
			if served != "-" {
				retired = retiredMark("claim-a")
			}
			cutoverVolumes(t, f.source, f.target, storeGenerationV1, served, retired)
			finishedCopy(t, f.target)
			if !migrated(f.target) {
				t.Fatal("the whole store is not one")
			}
			if err := damage(filepath.Join(f.target, "data")); err != nil {
				t.Fatal(err)
			}
			before := volumeFiles(t, f.dir)
			if migrated(f.target) || keepAdopted(f.target, io.Discard) != 2 || retire(realDisk, f.source, f.target, "claim-a") == nil {
				t.Errorf("%s was taken, with the served mark %q", name, served)
			}
			steps := [][]string{{"retire"}}
			if served != "-" {
				steps = append(steps, []string{"migrate", "--rerun"})
			}
			for _, step := range steps {
				var log bytes.Buffer
				if status := command(append(step, "--source="+f.source, "--target="+f.target, "--attempt=claim-a"), &log); status != 2 {
					t.Errorf("%s, served %q: %v ended with %d: %s", name, served, step, status, log.String())
				}
			}
			if volumeFiles(t, f.dir) != before {
				t.Errorf("%s, served %q: a volume changed", name, served)
			}
			if err := os.RemoveAll(filepath.Join(f.target, migrationState)); err != nil {
				t.Fatal(err)
			}
			if migrated(f.target) {
				t.Errorf("%s was taken without the record", name)
			}
		}
	}
}

// The migration marks no copy as finished that has no store.
func TestMigrationMarksNoIncompleteCopy(t *testing.T) {
	f := migratable(t)
	f.during(t, "rm \"$path/CURRENT\"")
	if claimed, err := migrateStore(context.Background(), f.migration); !claimed || err == nil {
		t.Fatal("a copy without a store was accepted")
	}
	if marker, _ := markerIn(f.target, storeGenerationMarker); marker != storeGenerationUnfinished {
		t.Fatalf("the copy is marked %q", marker)
	}
}

// A marker alone is not a copy: nothing is retired for it, and no setup serves it.
func TestOnlyAFinishedCopyIsMigrated(t *testing.T) {
	for _, tc := range []struct {
		name, generation, served string
		data, record, want       bool
	}{
		{"finished", "1\n", "-", true, true, true},
		{"served, and the record removed later", "1\n", "1\n", true, false, true},
		{"set up on an empty volume", "1\n", "-", true, false, false},
		{"set up, and ended before its store", "1\n", "-", false, false, false},
		{"without a store", "1\n", "-", false, true, false},
		{"unfinished", "migrating\n", "-", true, true, false},
		{"another served mark", "1\n", "2\n", true, false, false},
	} {
		f := migratable(t)
		cutoverVolumes(t, f.source, f.target, tc.generation, tc.served, "-")
		for name, there := range map[string]bool{"data": tc.data, migrationState: tc.record} {
			if there {
				if err := os.Mkdir(filepath.Join(f.target, name), 0700); err != nil {
					t.Fatal(err)
				}
			}
		}
		if tc.data {
			putStore(t, f.target)
		}
		if migrated(f.target) != tc.want {
			t.Errorf("%s: migrated = %v", tc.name, !tc.want)
		}
		if tc.served != "-" {
			continue
		}
		before := volumeFiles(t, f.dir)
		if err := retire(realDisk, f.source, f.target, "claim-a"); (err == nil) != tc.want || !tc.want && volumeFiles(t, f.dir) != before {
			t.Errorf("%s: retired = %v", tc.name, err == nil)
		}
	}
}

// A run that ended between making its first marker and writing it copied nothing.
func TestAnUnwrittenClaimIsTriedAgain(t *testing.T) {
	for _, tc := range []struct {
		name, marker string
		beside       string
		retired      string
		want         bool
	}{
		{"nothing written", "", "", "-", true},
		{"a part written", "migra", "", "-", true},
		{"another word", "x", "", "-", false},
		{"a finished marker cut short", "1", "", "-", false},
		{"beside a store", "", "data", "-", false},
		{"beside a file", "", "copied", "-", false},
		{"beside a retired source", "", "", retiredMark("claim-a"), false},
	} {
		f := migratable(t)
		f.rerun = true
		cutoverVolumes(t, f.source, f.target, tc.marker, "-", tc.retired)
		if err := os.Mkdir(filepath.Join(f.target, "lost+found"), 0700); err != nil {
			t.Fatal(err)
		}
		if tc.beside != "" {
			f.put(t, "target/"+tc.beside, "")
		}
		before := volumeFiles(t, f.target)
		claimed, err := migrateStore(context.Background(), f.migration)
		if (claimed && err == nil) != tc.want || !tc.want && volumeFiles(t, f.target) != before {
			t.Errorf("%s: migrated = %v (%v)", tc.name, claimed, err)
		}
		f = migratable(t)
		cutoverVolumes(t, f.source, f.target, tc.marker, "-", tc.retired)
		if claimed, err := migrateStore(context.Background(), f.migration); claimed || err == nil {
			t.Errorf("%s: migrated without being asked to rerun", tc.name)
		}
		// The discard's own check, without the one of the migration around it.
		if tc.retired != "-" && f.discard() == nil {
			t.Errorf("%s: discarded", tc.name)
		}
	}
	f := migratable(t)
	// The link is shorter than a whole marker, so only its kind tells.
	f.put(t, "e", "")
	if err := os.Symlink("../e", filepath.Join(f.target, storeGenerationMarker)); err != nil {
		t.Fatal(err)
	}
	if f.unwrittenClaim() {
		t.Error("a link was taken for a marker")
	}
}

// Only a refusal that wrote nothing says that both volumes are unchanged.
func TestARefusalAfterADiscardSaysSo(t *testing.T) {
	for _, generation := range []string{"", storeGenerationUnfinished, storeGenerationV1, "-"} {
		f := migratable(t)
		f.rerun, f.discarded = true, new(bool)
		cutoverVolumes(t, f.source, f.target, generation, "-", "-")
		if len(generation) > 2 || generation == storeGenerationV1 {
			finishedCopy(t, f.target)
		}
		before := volumeFiles(t, f.target)
		f.disk.syncEntry = func(string) error { return errors.New("disk") }
		f.put(t, "fail-preview", "")
		claimed, err := migrateStore(context.Background(), f.migration)
		if err == nil || *f.discarded != (volumeFiles(t, f.target) != before) || *f.discarded != (generation != "-") {
			t.Fatalf("%q: discarded = %v, %v", generation, *f.discarded, err)
		}
		message, status := migrationResult(claimed, *f.discarded, err)
		if status != 2 || strings.Contains(message, "Both volumes are unchanged") == *f.discarded {
			t.Errorf("%q: %d %s", generation, status, message)
		}
	}
}

// Two Pods never work on one target at once, whichever step each of them is in.
func TestEachStepHoldsTheTarget(t *testing.T) {
	f := migratable(t)
	cutoverVolumes(t, f.source, f.target, storeGenerationV1, "-", "-")
	finishedCopy(t, f.target)
	release, err := lockVolume(f.target)
	if err != nil {
		t.Fatal(err)
	}
	before := volumeFiles(t, f.dir)
	for _, args := range [][]string{{"retire"}, {"migrate", "--rerun"}, {"migrate", "--rerun", "adopted"}} {
		if len(args) == 3 {
			cutoverVolumes(t, f.source, f.target, "-", "-", retiredMark("claim-a"))
			before = volumeFiles(t, f.dir)
			args = args[:2]
		}
		var log bytes.Buffer
		if command(append(args, "--source="+f.source, "--target="+f.target, "--attempt=claim-a"), &log) != 2 || volumeFiles(t, f.dir) != before || args[0] == "migrate" && !strings.Contains(log.String(), "Both volumes are unchanged") {
			t.Errorf("%v worked on a held target: %s", args, log.String())
		}
	}
	if err := os.Remove(filepath.Join(f.source, storeGenerationMarker)); err != nil {
		t.Fatal(err)
	}
	release()
	var log bytes.Buffer
	if command([]string{"retire", "--source=" + f.source, "--target=" + f.target, "--attempt=claim-a"}, &log) != 0 {
		t.Errorf("the released target was refused: %s", log.String())
	}
	if again, err := lockVolume(f.target); err != nil {
		t.Error("a step keeps the target after it ended")
	} else {
		again()
	}
	r, started := runtimeFixture(t, matchedTools(t, "1.2.1"))
	if release, err = lockVolume(r.dataDir); err != nil {
		t.Fatal(err)
	}
	if startsServer(t, inputsFor(t, "1.2.1"), r, started) {
		t.Error("the setup started on a held volume")
	}
	release()
	if !startsServer(t, inputsFor(t, "1.2.1"), r, started) {
		t.Error("the setup refused a released volume")
	}
}

// Nothing is discarded behind a link in the target's place.
func TestDiscardDoesNotFollowALinkedTarget(t *testing.T) {
	for _, generation := range []string{"", storeGenerationUnfinished, storeGenerationV1} {
		f := migratable(t)
		f.rerun = true
		cutoverVolumes(t, f.source, f.target, generation, "-", "-")
		if generation != "" {
			finishedCopy(t, f.target)
		}
		before := volumeFiles(t, f.target)
		volume := f.target
		f.target += "-link"
		if err := os.Symlink(volume, f.target); err != nil {
			t.Fatal(err)
		}
		if claimed, err := migrateStore(context.Background(), f.migration); claimed || err == nil || volumeFiles(t, volume) != before {
			t.Errorf("%q: a linked target was discarded", generation)
		}
	}
}

// Production's Pod holds the 1.x volume alone. The whole setup runs on one that was
// restored by itself, as the switch marked it or after the migration's record was removed,
// and starts no server on any other: above all not on an empty one, which the 1.x setup
// would otherwise make its own.
func TestTheSetupStartsOnlyOnARestored1xStore(t *testing.T) {
	restored := map[string]string{storeGenerationMarker: storeGenerationV1, servedMarker: storeGenerationV1, "data/CURRENT": "MANIFEST-000001\n", "data/mail": "received on 1.x",
		migrationState + "/answers.toml": "x", ".private-mail-bootstrap.lock": "", ".velero/b7e1": "", "lost+found/x": ""}
	type restoredCase struct {
		name, version string
		without       []string
		with          map[string]string
		starts        bool
		damage        func(string) error
	}
	cases := []restoredCase{
		{name: "as the backup holds it", version: "1.2.1", starts: true},
		{name: "without the migration's record", version: "1.2.1", without: []string{migrationState + "/answers.toml"}, starts: true},
		{name: "without the served mark", version: "1.2.1", without: []string{servedMarker}, starts: true},
		{name: "without the record and the served mark", version: "1.2.1", without: []string{servedMarker, migrationState + "/answers.toml"}},
		{name: "without its generation", version: "1.2.1", without: []string{storeGenerationMarker}},
		{name: "without its store", version: "1.2.1", without: []string{"data/CURRENT", "data/mail"}},
		{name: "an empty claim", version: "1.2.1", without: slices.Collect(maps.Keys(restored))},
		{name: "an unfinished copy", version: "1.2.1", with: map[string]string{storeGenerationMarker: storeGenerationUnfinished}},
		{name: "the old store", version: "1.2.1", without: []string{servedMarker, migrationState + "/answers.toml", storeGenerationMarker}},
		{name: "the retired old store", version: "1.2.1", with: map[string]string{storeGenerationMarker: retiredMark("claim-a")}},
		{name: "a 0.16 setup on it", version: "0.16.27"},
		{name: "a 0.16 setup without the flag on it", version: "0.16.27", with: map[string]string{"": "no flag"}},
	}
	for name, damage := range incomplete {
		cases = append(cases, restoredCase{name: name, version: "1.2.1", damage: damage})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := checkInputs(t)
			for name, value := range map[string]string{"maintainer-password": strings.Repeat("B", 40), "agent-password": strings.Repeat("C", 40), "relay-password": testRelayPassword} {
				writeCheckInput(t, dir, name, value)
			}
			server := newStoredServer(t, tc.version, nil)
			started := filepath.Join(t.TempDir(), "started")
			server.recoveryCredential = started + ".credential"
			server.live = func() bool {
				_, err := os.Stat(started)
				return err == nil
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			v := matchedTools(t, tc.version)
			binary, cli := v.write(t, "exec '"+executable+"' \"$@\"")
			if err := os.WriteFile(cli, []byte("#!/bin/sh\nif [ \"$1\" = --version ]; then printf '%s\\n' '"+v.cli+"'; exit; fi\nexec '"+executable+"' '-test.run=^TestSetupCLI$' setup-cli \"$3\"\n"), 0700); err != nil { // #nosec G306 -- an executable fixture.
				t.Fatal(err)
			}
			r := bootstrapRuntime{server: binary, serverArgs: []string{"-test.run=^TestOwnedBootstrapChild$", "--", started}, cli: cli, dataDir: t.TempDir(), url: server.URL, startup: 20 * time.Second, shutdown: 10 * time.Second}
			r.names.runtimeVersion.value, r.names.migratedStore = tc.version, tc.with[""] == ""
			r.applicationFile, r.applicationDigest = applicationAssetFixture(t)
			files := maps.Clone(restored)
			for _, name := range tc.without {
				delete(files, name)
			}
			for name, content := range tc.with {
				if name != "" {
					files[name] = content
				}
			}
			for name, content := range files {
				path := filepath.Join(r.dataDir, name)
				if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0700), os.WriteFile(path, []byte(content), 0600)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.damage != nil {
				if err := tc.damage(filepath.Join(r.dataDir, "data")); err != nil {
					t.Fatal(err)
				}
			}
			before := volumeFiles(t, r.dataDir)
			err = bootstrap(t.Context(), dir, r)
			if tc.damage != nil && volumeFiles(t, r.dataDir) != before {
				t.Error("the setup changed an incomplete store")
			}
			_, statErr := os.Stat(started)
			if (err == nil) != tc.starts || (statErr == nil) != tc.starts {
				t.Fatalf("succeeded = %v (%v), a server started = %v, want %v", err == nil, err, statErr == nil, tc.starts)
			}
			if tc.damage != nil {
				return
			}
			for name, content := range files {
				if found, err := os.ReadFile(filepath.Join(r.dataDir, name)); err != nil || string(found) != content {
					t.Errorf("%s changed", name)
				}
			}
			if _, err := os.Lstat(filepath.Join(r.dataDir, storeGenerationMarker)); files[storeGenerationMarker] == "" && !os.IsNotExist(err) {
				t.Error("the setup marked a volume that it refused")
			}
		})
	}
}

// Production's state after the switch. Whatever image starts there, its migration keeps
// the copy, through the whole command and without asking for a tool, and the retirement
// changes nothing. With any one mark gone or foreign, a start migrates and discards
// nothing either.
func TestAServedStoreIsNeverMigratedAgain(t *testing.T) {
	served := func(t *testing.T) migrationFixture {
		f := migratable(t)
		f.rerun = true
		cutoverVolumes(t, f.source, f.target, storeGenerationV1, storeGenerationV1, retiredMark("claim-a"))
		finishedCopy(t, f.target)
		f.put(t, "target/data/mail", "received on 1.x")
		return f
	}
	f := served(t)
	before := volumeFiles(t, f.dir)
	for _, start := range []string{"first", "second"} {
		for _, step := range [][]string{{"migrate", "--rerun"}, {"retire"}} {
			var log bytes.Buffer
			if status := command(append(step, "--source="+f.source, "--target="+f.target, "--attempt=claim-a"), &log); status != 0 || volumeFiles(t, f.dir) != before {
				t.Fatalf("%s start: %v ended with %d: %s", start, step, status, log.String())
			}
			if step[0] == "migrate" && log.String() != "Email store already migrated and adopted; nothing was changed.\n" {
				t.Fatalf("%s start: %s", start, log.String())
			}
		}
	}
	profile, err := schemaFor("1.2.1")
	if err != nil || verifyMigrated(f.target, profile, true) != nil {
		t.Fatal("the setup refuses the served store")
	}
	old, err := schemaFor("0.16.27")
	if err != nil || verifyMigrated(f.target, old, true) == nil || verifyStoreGeneration(f.source, old) == nil || verifyStoreGeneration(f.target, old) == nil || verifyStoreGeneration(f.source, profile) == nil {
		t.Fatal("a 0.16 setup takes one of the stores, or a 1.x setup the old one")
	}
	for _, mark := range []string{"source/" + storeGenerationMarker, "target/" + storeGenerationMarker, "target/" + servedMarker} {
		for _, content := range []string{"", "-", "other\n", "retired claim-b\n"} {
			f := served(t)
			f.put(t, mark, content)
			if content == "-" {
				if err := os.Remove(filepath.Join(f.dir, mark)); err != nil {
					t.Fatal(err)
				}
			}
			before := volumeFiles(t, f.target)
			v, err := readVolumes(f.source, f.target)
			if err == nil && v.adopted("claim-a") {
				// Only the served mark can be gone, and then the old store's mark decides.
				if mark != "target/"+servedMarker || content != "-" || keepAdopted(f.target, io.Discard) != 0 {
					t.Errorf("%s as %q: the copy was adopted", mark, content)
				}
			} else if claimed, err := migrateStore(context.Background(), f.migration); claimed || err == nil || f.log() != "" {
				t.Errorf("%s as %q: migrated = %v, %v, and the tool was asked: %s", mark, content, claimed, err, f.log())
			}
			if volumeFiles(t, f.target) != before {
				t.Errorf("%s as %q: the served store changed", mark, content)
			}
		}
	}
	// Another activation's name adopts nothing.
	f = served(t)
	before = volumeFiles(t, f.dir)
	if claimed, err := migrateStore(context.Background(), f.migration); claimed || err == nil || volumeFiles(t, f.dir) != before {
		t.Error("a served store was migrated under another name")
	}
}
