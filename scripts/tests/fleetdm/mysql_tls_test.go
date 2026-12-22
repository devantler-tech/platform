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

	"gopkg.in/yaml.v3"
)

func assertMySQLServingCertificate(t *testing.T, doc *yaml.Node) {
	t.Helper()
	var cert struct {
		Spec struct {
			SecretName string   `yaml:"secretName"`
			DNSNames   []string `yaml:"dnsNames"`
			PrivateKey struct {
				RotationPolicy string `yaml:"rotationPolicy"`
			} `yaml:"privateKey"`
			IssuerRef struct{ Name, Kind string } `yaml:"issuerRef"`
		}
	}
	if err := doc.Decode(&cert); err != nil {
		t.Fatal(err)
	}
	spec := cert.Spec
	if spec.SecretName != "fleetdm-mysql-server" || spec.PrivateKey.RotationPolicy != "Always" ||
		spec.IssuerRef.Kind != "Issuer" || spec.IssuerRef.Name != "fleetdm-mysql-ca" ||
		!slices.Contains(spec.DNSNames, "fleetdm-mysql.fleetdm.svc.cluster.local") {
		t.Fatal("Fleet MySQL needs a renewable serving certificate valid for its workload endpoint")
	}
}

func assertMySQLServingTransport(t *testing.T, containers []renderedContainer, volumes []renderedCredentialVolume, enabled bool) {
	t.Helper()
	index := slices.IndexFunc(containers, func(container renderedContainer) bool { return container.Name == "mysql" })
	if index == -1 {
		t.Fatal("the StatefulSet must run MySQL")
	}
	mysql := containers[index]
	hasTLS := slices.ContainsFunc(volumes, func(volume renderedCredentialVolume) bool {
		return volume.Name == "mysql-serving-tls" && volume.Secret != nil && volume.Secret.SecretName == "fleetdm-mysql-server"
	})
	if !enabled {
		if hasTLS || slices.Contains(mysql.Command, "/fleet-mysql-tls-bootstrap/start.sh") {
			t.Fatal("the default workload must leave Fleet MySQL TLS rollout disabled")
		}
		return
	}
	if !hasTLS || !slices.Equal(mysql.Command, []string{"/bin/sh", "/fleet-mysql-tls-bootstrap/start.sh"}) ||
		!slices.Equal(mysql.Args, []string{
			"--event-scheduler=ON", "--ssl-ca=/fleet-mysql-tls/ca.crt",
			"--ssl-cert=/fleet-mysql-tls/tls.crt", "--ssl-key=/fleet-mysql-tls/tls.key",
		}) {
		t.Fatal("MySQL must serve the enrolled certificate with automatic reloads enabled")
	}
	var servingMounted, initialized, startupMounted bool
	for _, mount := range mysql.VolumeMounts {
		servingMounted = servingMounted || (mount.Name == "mysql-serving-tls" && mount.MountPath == "/fleet-mysql-tls" && mount.ReadOnly)
		startupMounted = startupMounted || (mount.Name == "mysql-tls-bootstrap" && mount.MountPath == "/fleet-mysql-tls-bootstrap" && mount.ReadOnly)
		initialized = initialized || (mount.Name == "mysql-tls-bootstrap" && mount.MountPath == "/docker-entrypoint-initdb.d/40-fleet-tls-reload.sql" && mount.SubPath == "reload.sql" && mount.ReadOnly)
	}
	if !servingMounted || !initialized || !startupMounted {
		t.Fatal("the rendered database must provision the TLS event on both cold and existing storage")
	}
}

func assertMySQLStartupScripts(t *testing.T, startup string) {
	t.Helper()
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	wrapper := filepath.Join(dir, "mysql-start.sh")
	entrypoint := filepath.Join(dir, "chart-entrypoint")
	writeFixture(t, entrypoint, "#!/bin/sh\nprintf '%s\\n' \"$@\"\n", 0o700)
	startup = strings.NewReplacer("/var/lib/mysql/mysql", filepath.Join(data, "mysql"), "/usr/local/bin/docker-entrypoint.sh", entrypoint).Replace(startup)
	writeFixture(t, wrapper, startup, 0o600)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	run := func(want string) {
		t.Helper()
		out, err := exec.CommandContext(ctx, "/bin/sh", wrapper, "--event-scheduler=ON").Output()
		if err != nil || string(out) != want {
			t.Fatalf("the Fleet wrapper did not preserve the chart's MySQL entry point: %v", err)
		}
	}
	run("mysqld\n--event-scheduler=ON\n")
	if err := os.MkdirAll(filepath.Join(data, "mysql"), 0o700); err != nil {
		t.Fatal(err)
	}
	run("mysqld\n--init-file=/fleet-mysql-tls-bootstrap/reload.sql\n--event-scheduler=ON\n")
}
