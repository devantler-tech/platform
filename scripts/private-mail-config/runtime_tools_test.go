package main

import (
	"bytes"
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// toolVersions are what a fixture's server and CLI print when asked.
type toolVersions struct{ server, cli string }

// matchedTools are the versions that the setup requires for a runtime version.
func matchedTools(t *testing.T, version string) toolVersions {
	t.Helper()
	profile, err := schemaFor(version)
	if err != nil {
		t.Fatal(err)
	}
	return toolVersions{profile.version, "stalwart-cli " + profile.cli}
}

// write makes the two tools. The server runs the given commands when it is asked to
// serve. Like the real one, it does that whatever its arguments when CONFIG_PATH is set.
func (v toolVersions) write(t *testing.T, serve string) (server, cli string) {
	t.Helper()
	t.Setenv("CONFIG_PATH", "/etc/stalwart/config.json")
	dir := t.TempDir()
	server, cli = filepath.Join(dir, "server"), filepath.Join(dir, "cli")
	for path, body := range map[string]string{
		server: "#!/bin/sh\nif [ -z \"$CONFIG_PATH\" ] && [ \"$1\" = --version ]; then printf '%s\\n' '" + v.server + "'; exit; fi\n" + serve + "\n",
		cli:    "#!/bin/sh\n[ \"$1\" = --version ] || exit 1\nprintf '%s\\n' '" + v.cli + "'\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return server, cli
}

// runtimeFixture is a setup whose server records that it started and never serves.
// The server inherits that termination is ignored: a setup that refuses only after it
// started the server cannot stop it before the record exists.
func runtimeFixture(t *testing.T, v toolVersions) (r bootstrapRuntime, started string) {
	t.Helper()
	signal.Ignore(syscall.SIGTERM)
	t.Cleanup(func() { signal.Reset(syscall.SIGTERM) })
	started = filepath.Join(t.TempDir(), "started")
	server, cli := v.write(t, "printf started > '"+started+"'")
	r = bootstrapRuntime{server: server, cli: cli, dataDir: t.TempDir(), url: "http://127.0.0.1:1", startup: 200 * time.Millisecond, shutdown: 10 * time.Second}
	r.applicationFile, r.applicationDigest = applicationAssetFixture(t)
	return r, started
}

// inputsFor are the setup's inputs, with a runtime version unless it is empty.
func inputsFor(t *testing.T, version string) string {
	t.Helper()
	dir := bootstrapInputs(t)
	if version == "" {
		return dir
	}
	path := filepath.Join(dir, "settings.json")
	settings, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	settings = bytes.Replace(settings, []byte("{"), []byte(`{"runtimeVersion":"`+version+`",`), 1)
	if err := os.WriteFile(path, settings, 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// startsServer runs a fixture's setup, which never succeeds, and reports whether it
// started the server.
func startsServer(t *testing.T, dir string, r bootstrapRuntime, started string) bool {
	t.Helper()
	if bootstrap(context.Background(), dir, r) == nil {
		t.Fatal("non-serving fixture unexpectedly bootstrapped")
	}
	_, err := os.Stat(started)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

// TestEveryRuntimeChecksMatchedToolsBeforeOpeningTheDatastore fences incompatible native binaries.
func TestEveryRuntimeChecksMatchedToolsBeforeOpeningTheDatastore(t *testing.T) {
	for _, tc := range []struct {
		selected, server, cli string
		starts                bool
	}{
		{"", "0.16.27", "stalwart-cli 1.0.14", true},
		{"", "1.2.1", "stalwart-cli 2.0.1", false},
		{"", "1.2.1", "stalwart-cli 1.0.14", false},
		{"", "0.16.28", "stalwart-cli 1.0.14", false},
		{"", "0.16.27", "stalwart-cli 2.0.1", false},
		{"0.16.27", "0.16.27", "stalwart-cli 1.0.14", true},
		{"0.16.27", "1.2.1", "stalwart-cli 1.0.14", false},
		{"0.16.27", "", "stalwart-cli 1.0.14", false},
		{"0.16.27", "0.16.27", "", false},
		{"1.2.1", "1.2.1", "stalwart-cli 2.0.1", true},
		{"1.2.1", "0.16.27", "stalwart-cli 2.0.1", false},
		{"1.2.1", "1.2.0", "stalwart-cli 2.0.1", false},
		{"1.2.1", "1.2.1 extra", "stalwart-cli 2.0.1", false},
		{"1.2.1", "1.2.1", "stalwart-cli 1.0.14", false},
		{"1.2.1", "1.2.1", "stalwart-cli 2.0.0", false},
		{"1.3.2", "1.3.2", "stalwart-cli 2.0.2", true},
		{"1.3.2", "1.2.1", "stalwart-cli 2.0.1", false},
		{"1.3.2", "1.3.2", "stalwart-cli 2.0.1", false},
		{"1.2.1", "1.3.2", "stalwart-cli 2.0.2", false},
	} {
		t.Run(tc.selected+"/"+tc.server+"/"+tc.cli, func(t *testing.T) {
			r, started := runtimeFixture(t, toolVersions{tc.server, tc.cli})
			if startsServer(t, inputsFor(t, tc.selected), r, started) != tc.starts {
				t.Fatal("unmatched tools opened the datastore, or matched tools were refused")
			}
			if _, err := os.Lstat(filepath.Join(r.dataDir, storeGenerationMarker)); !tc.starts && !os.IsNotExist(err) {
				t.Fatal("unmatched tools marked the volume")
			}
		})
	}
}
