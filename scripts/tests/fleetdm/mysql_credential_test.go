package fleetdm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type renderedCredentialVolume struct {
	Name   string
	Secret *struct {
		SecretName string `yaml:"secretName"`
		Items      []struct{ Key, Path string }
	}
	EmptyDir *struct{ Medium string } `yaml:"emptyDir"`
}

func assertFleetMySQLGeneration(t *testing.T, server, migration renderedContainer, init []renderedContainer, volumes []renderedCredentialVolume, script string) {
	t.Helper()
	captureIndex := slices.IndexFunc(init, func(c renderedContainer) bool { return c.Name == "fleet-mysql-credential-init" })
	migrationIndex := slices.IndexFunc(init, func(c renderedContainer) bool { return c.Name == migration.Name })
	if captureIndex < 0 || migrationIndex <= captureIndex {
		t.Fatal("Fleet must capture the MySQL credential before migrating the database")
	}
	capture := init[captureIndex]
	command := []string{"/bin/sh", "/fleet-mysql-config/credential.sh"}
	if capture.Image != server.Image || capture.TerminationMessagePolicy != "File" ||
		!slices.Equal(capture.Command, command) ||
		!slices.Equal(capture.Args, []string{"capture", "/fleet-mysql-session", "/fleet-mysql-source", "/dev/termination-log"}) {
		t.Fatal("Fleet MySQL capture must report only the generation it froze")
	}
	if !slices.Equal(migration.Command, command) ||
		!slices.Equal(migration.Args, []string{"launch", "/fleet-mysql-session", "/usr/bin/fleet", "prepare", "db"}) ||
		!slices.Equal(server.Command, command) || len(server.Args) < 3 ||
		!slices.Equal(server.Args[:2], []string{"launch", "/fleet-mysql-session"}) {
		t.Fatal("Fleet startup and database preparation must use the same local credential snapshot")
	}
	for _, consumer := range []renderedContainer{server, migration} {
		for _, env := range consumer.Env {
			if env.Name == "FLEET_MYSQL_PASSWORD" {
				t.Fatal("Fleet must get the MySQL password from the snapshot that produced its receipt")
			}
		}
		var sealedSnapshot bool
		for _, mount := range consumer.VolumeMounts {
			if mount.Name == "mysql-credential-source" {
				t.Fatal("Fleet must only see its MySQL startup snapshot")
			}
			sealedSnapshot = sealedSnapshot || (mount.Name == "mysql-credential-snapshot" && mount.MountPath == "/fleet-mysql-session" && mount.ReadOnly)
		}
		if !sealedSnapshot {
			t.Fatal("the Fleet consumer must mount its credential snapshot read-only")
		}
	}
	var projection, snapshot bool
	for _, volume := range volumes {
		switch volume.Name {
		case "mysql-credential-source":
			if volume.Secret == nil || volume.Secret.SecretName != "mysql" {
				t.Fatal("Fleet must mount its dedicated MySQL projection")
			}
			items := volume.Secret.Items
			projection = len(items) == 2 && items[0].Key == "mysql-password" && items[0].Path == "mysql-password" &&
				items[1].Key == "mysql-generation" && items[1].Path == "mysql-generation"
		case "mysql-credential-snapshot":
			snapshot = volume.EmptyDir != nil && volume.EmptyDir.Medium == "Memory"
		}
	}
	if !projection || !snapshot {
		t.Fatal("the MySQL projection must only expose application data and snapshot it in memory")
	}
	assertMySQLCredentialScript(t, script)
}

func assertMySQLCredentialScript(t *testing.T, script string) {
	t.Helper()
	const original = "  fixture application password\n\n"
	generation := strings.Repeat("a", 32)
	for _, test := range []struct {
		name, password, generation, receipt string
	}{
		{name: "snapshotted credential", password: original, generation: generation, receipt: generation},
		{name: "legacy credential", password: original, receipt: "legacy"},
		{name: "malformed generation", password: original, generation: generation + "\n"},
		{name: "missing application password"},
	} {
		t.Run(test.name, func(t *testing.T) {
			projection, state := t.TempDir(), t.TempDir()
			entrypoint := filepath.Join(state, "credential.sh")
			receipt := filepath.Join(state, "termination-log")
			writeFixture(t, entrypoint, script, 0o600)
			revision := filepath.Join(projection, "..2026-active")
			if err := os.Mkdir(revision, 0o700); err != nil {
				t.Fatal(err)
			}
			active := filepath.Join(projection, "..data")
			if err := os.Symlink(filepath.Base(revision), active); err != nil {
				t.Fatal(err)
			}
			if test.password != "" {
				writeFixture(t, filepath.Join(revision, "mysql-password"), test.password, 0o600)
			}
			if test.generation != "" {
				writeFixture(t, filepath.Join(revision, "mysql-generation"), test.generation, 0o600)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			output, err := exec.CommandContext(ctx, "/bin/sh", entrypoint, "capture", state, projection, receipt).CombinedOutput()
			if test.receipt == "" {
				_, receiptErr := os.Stat(receipt)
				if err == nil || !os.IsNotExist(receiptErr) {
					t.Fatal("Fleet accepted an invalid projection or published its generation")
				}
				return
			}
			if err != nil {
				t.Fatalf("Fleet MySQL snapshot failed: %v: %s", err, output)
			}
			message, err := os.ReadFile(receipt)
			if err != nil || string(message) != "fleet-mysql-generation="+test.receipt+"\n" {
				t.Fatal("Fleet must only acknowledge the MySQL generation it captured")
			}
			publishProjection(t, projection, "..2026-successor", "another fixture password", "", false)
			started, err := exec.CommandContext(ctx, "/bin/sh", entrypoint, "launch", state, "/bin/sh", "-c", `printf '%s' "$FLEET_MYSQL_PASSWORD"`).Output()
			if err != nil || string(started) != original {
				t.Fatal("Fleet must keep the original credential bytes after the projection moved")
			}
		})
	}
}
