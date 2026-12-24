package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSelectBackup(t *testing.T) {
	cutoff := time.Date(2026, 12, 15, 18, 30, 0, 0, time.UTC)
	cases := []struct {
		name, catalogue, backup string
	}{
		{
			name: "select newest completed backup before the rebuild, including timezone offsets",
			catalogue: `{"backups_list":[
				{"backup_id":"20261215T172000","status":"DONE","end_time_iso":"2026-12-15T17:22:05.001+00:00"},
				{"backup_id":"20261215T183000","status":"DONE","end_time_iso":"2026-12-15T18:31:00Z"},
				{"backup_id":"20261215T182500","status":"FAILED"},
				{"backup_id":"20261215T181000","status":"DONE","end_time_iso":"2026-12-15T19:19:00+01:00"},
				{"backup_id":"20261215T182800","status":"DONE","end_time_iso":"2026-12-15T18:30:00Z"}
			]}`,
			backup: "20261215T181000",
		},
		{
			name:      "no eligible backup",
			catalogue: `{"backups_list":[{"backup_id":"20261215T181000","status":"WAITING_FOR_WALS"}]}`,
		},
		{
			name:      "completed backup with missing finish time",
			catalogue: `{"backups_list":[{"backup_id":"20261215T181000","status":"DONE"}]}`,
		},
		{
			name: "repeated completed backup id",
			catalogue: `{"backups_list":[
				{"backup_id":"20261215T181000","status":"DONE","end_time_iso":"2026-12-15T18:11:00Z"},
				{"backup_id":"20261215T181000","status":"DONE","end_time_iso":"2026-12-15T18:12:00Z"}
			]}`,
		},
		{
			name:      "unreadable catalogue",
			catalogue: `{"backups_list":[]}{"backups_list":[]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backup, err := newestBackup(strings.NewReader(tc.catalogue), cutoff)
			if tc.backup == "" && err == nil {
				t.Fatal("an ineligible catalogue selected a backup")
			}
			if tc.backup != "" && (err != nil || backup.Backup != tc.backup) {
				t.Fatalf("newestBackup() = %q, %v; want %q", backup.Backup, err, tc.backup)
			}
		})
	}
}

const freshArchive = `{
  "cluster": {
    "apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
    "metadata": {"name":"umami-db","namespace":"umami","uid":"11111111-1111-4111-8111-111111111111","creationTimestamp":"2026-12-15T18:31:00Z"},
	  "spec": {"imageName":"ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie","storage":{"size":"5Gi","storageClass":"longhorn-v2"},
	    "plugins":[{"name":"barman-cloud.cloudnative-pg.io","isWALArchiver":true,"parameters":{"barmanObjectName":"umami-db","serverName":"umami-db-dr-12345-1"}}]}
  },
  "store": {
    "apiVersion": "barmancloud.cnpg.io/v1", "kind": "ObjectStore",
    "metadata": {"name":"umami-db","namespace":"umami","uid":"22222222-2222-4222-8222-222222222222","creationTimestamp":"2026-12-15T18:31:00Z"},
    "spec": {"configuration": {"destinationPath":"s3://fixture-archive/cnpg/umami-db","endpointURL":"https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com",
      "s3Credentials":{"accessKeyId":{"name":"umami-db-backup-r2","key":"ACCESS_KEY_ID"},"secretAccessKey":{"name":"umami-db-backup-r2","key":"SECRET_ACCESS_KEY"},"region":{"name":"umami-db-backup-r2","key":"REGION"}}}}
  }
}`

func TestCatalogueJobRunsContainerAsNonRoot(t *testing.T) {
	image := "ghcr.io/cloudnative-pg/plugin-barman-cloud-sidecar:v0.9.0@sha256:" + strings.Repeat("a", 64)
	args := []string{"catalogue", "2026-12-15T18:30:00Z", "12345-1", "umami-db", image}
	var output bytes.Buffer
	if err := run(args, strings.NewReader(freshArchive), &output); err != nil {
		t.Fatal(err)
	}
	var job struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						SecurityContext struct{ RunAsNonRoot bool }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(output.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	containers := job.Spec.Template.Spec.Containers
	if len(containers) != 1 || !containers[0].SecurityContext.RunAsNonRoot {
		t.Fatal("the catalogue container must explicitly set runAsNonRoot")
	}
}

func TestPlanKeepsRecoveryClusterSeparateFromTheWriter(t *testing.T) {
	const runID = "12345-1"
	const backup = "20261215T170000"
	const cutoff = "2026-12-15T18:30:00Z"
	var output bytes.Buffer
	if err := run([]string{"cluster", cutoff, runID, "umami-db-dr-777-1", backup}, strings.NewReader(freshArchive), &output); err != nil {
		t.Fatal(err)
	}
	var emitted struct {
		Metadata struct{ Name, Namespace string }
		Spec     struct {
			Plugins   []plugin
			Bootstrap struct {
				Recovery struct {
					RecoveryTarget struct{ BackupID string }
				}
			}
			ExternalClusters []struct{ Plugin plugin }
		}
	}
	if err := json.Unmarshal(output.Bytes(), &emitted); err != nil {
		t.Fatal(err)
	}
	if emitted.Metadata.Name != "umami-recovered-"+runID || emitted.Metadata.Namespace != namespace ||
		emitted.Spec.Bootstrap.Recovery.RecoveryTarget.BackupID != backup || len(emitted.Spec.ExternalClusters) != 1 ||
		emitted.Spec.ExternalClusters[0].Plugin.Parameters["serverName"] != "umami-db-dr-777-1" || len(emitted.Spec.Plugins) != 1 ||
		emitted.Spec.Plugins[0].IsWALArchiver || emitted.Spec.Plugins[0].Enabled == nil || *emitted.Spec.Plugins[0].Enabled {
		t.Fatal("recovery manifest must bind the eligible backup without becoming an archive writer")
	}
}

func TestPlanRefusesUnboundArchive(t *testing.T) {
	for _, replacement := range [][2]string{
		{"2026-12-15T18:31:00Z", "2026-12-15T17:59:59Z"},
		{".r2.cloudflarestorage.com", ".example.test"},
		{"\"SECRET_ACCESS_KEY\"", "\"UNEXPECTED_SECRET\""},
		{"/cnpg/umami-db", "/cnpg/another-db"},
	} {
		input := strings.NewReader(strings.Replace(freshArchive, replacement[0], replacement[1], 1))
		var output bytes.Buffer
		if err := run([]string{"cluster", "2026-12-15T18:30:00Z", "12345-1", "umami-db", "20261215T170000"}, input, &output); err == nil || output.Len() != 0 {
			t.Errorf("unexpected manifest for %q", replacement)
		}
	}
}

func TestCatalogueUsesOnlyTheDeclaredArchiveSession(t *testing.T) {
	const selector = `"sessionToken":{"name":"umami-db-backup-r2","key":"SESSION_TOKEN"},`
	const image = "ghcr.io/cloudnative-pg/plugin-barman-cloud-sidecar:v0.16.0@sha256:c669259e20ed1e11fad821f735c396c19d929985aa05b9544b13ecc8b5a386d0"
	for _, test := range []struct {
		name, selector      string
		wantSession, refuse bool
	}{
		{name: "existing static credential"},
		{name: "temporary credential", selector: selector, wantSession: true},
		{name: "unbound session", selector: strings.Replace(selector, "umami-db-backup-r2", "another-secret", 1), refuse: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := strings.NewReader(strings.Replace(freshArchive, `"s3Credentials":{`, `"s3Credentials":{`+test.selector, 1))
			var output bytes.Buffer
			err := run([]string{"catalogue", "2026-12-15T18:30:00Z", "12345-1", "umami-db", image}, input, &output)
			if test.refuse {
				if err == nil || output.Len() != 0 {
					t.Fatal("the catalogue job accepted a session from an unrelated secret")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			const env = `"name":"AWS_SESSION_TOKEN","valueFrom":{"secretKeyRef":{"name":"umami-db-backup-r2","key":"SESSION_TOKEN"}}`
			if strings.Contains(output.String(), env) != test.wantSession {
				t.Fatal("the catalogue job did not respect the archive's explicit session selector")
			}
		})
	}
}

func TestSelectArchiveAfterAnotherRebuild(t *testing.T) {
	cutoff := time.Date(2026, 12, 15, 18, 30, 0, 0, time.UTC)
	catalogue := `[
		{"server":"umami-db","catalogue":{"backups_list":[{"backup_id":"20261214T170000","status":"DONE","end_time_iso":"2026-12-14T17:20:00Z"}]}},
		{"server":"umami-db-dr-12345-1","catalogue":{"backups_list":[{"backup_id":"20261215T180000","status":"DONE","end_time_iso":"2026-12-15T18:15:00Z"}]}},
		{"server":"umami-db-dr-12346-1","catalogue":{"backups_list":[{"backup_id":"20261215T183000","status":"DONE","end_time_iso":"2026-12-15T18:31:00Z"}]}}
	]`
	choice, err := selectArchive(strings.NewReader(catalogue), cutoff)
	if err != nil || choice.Server != "umami-db-dr-12345-1" || choice.Backup != "20261215T180000" {
		t.Fatalf("selectArchive() = %+v, %v; want the backup from the preceding rebuild", choice, err)
	}
	ambiguous := strings.Replace(catalogue, "2026-12-14T17:20:00Z", "2026-12-15T18:15:00Z", 1)
	if _, err := selectArchive(strings.NewReader(ambiguous), cutoff); err == nil {
		t.Fatal("an unclear archive must stop recovery")
	}
}
