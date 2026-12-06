package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestBackupTargetRequiresFixedObjectsAndCloudflareOrigin rejects invented deployment facts.
func TestBackupTargetRequiresFixedObjectsAndCloudflareOrigin(t *testing.T) {
	object := func(kind, namespace, name string, data map[string]string) []byte {
		b, err := json.Marshal(map[string]any{"kind": kind, "metadata": map[string]string{"name": name, "namespace": namespace}, "data": data})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	encode := func(value string) string { return base64.StdEncoding.EncodeToString([]byte(value)) }
	endpoint := "https://" + strings.Repeat("a", 32) + ".r2.cloudflarestorage.com"
	baseValues := map[string]string{"r2_endpoint": endpoint, "r2_bucket": "fixture-backups", "r2_recovery_bucket": "fixture-backups"}
	base := object("ConfigMap", "flux-system", "variables-base", baseValues)
	cluster := object("ConfigMap", "flux-system", "variables-cluster", map[string]string{"r2_recovery_bucket": "fixture-recovery"})
	sharedValues := map[string]string{"r2_access_key_id": encode(strings.Repeat("d", 32)), "r2_secret_access_key": encode(strings.Repeat("e", 64))}
	secret := object("Secret", "flux-system", "variables-cluster", sharedValues)
	keys := object("Secret", "openbao", "vault-snapshot-r2", map[string]string{"access_key_id": encode(strings.Repeat("b", 32)), "secret_access_key": encode(strings.Repeat("c", 64))})
	without := func(values map[string]string, name string) map[string]string {
		copied := map[string]string{}
		for key, value := range values {
			if key != name {
				copied[key] = value
			}
		}
		return copied
	}
	for _, test := range []string{"complete", "base-default", "missing-target", "missing-recovery-bucket", "missing-shared-key", "wrong-namespace", "external-origin", "invalid-key", "ambiguous-bucket", "ambiguous-recovery-bucket"} {
		t.Run(test, func(t *testing.T) {
			b, c, s, k := append([]byte(nil), base...), cluster, secret, keys
			wantRecovery := "fixture-recovery"
			switch test {
			case "base-default":
				c = object("ConfigMap", "flux-system", "variables-cluster", map[string]string{})
				wantRecovery = "fixture-backups"
			case "missing-target":
				b = object("ConfigMap", "flux-system", "variables-base", map[string]string{})
			case "missing-recovery-bucket":
				b = object("ConfigMap", "flux-system", "variables-base", without(baseValues, "r2_recovery_bucket"))
				c = object("ConfigMap", "flux-system", "variables-cluster", map[string]string{})
			case "missing-shared-key":
				s = object("Secret", "flux-system", "variables-cluster", without(sharedValues, "r2_secret_access_key"))
			case "wrong-namespace":
				k = []byte(strings.Replace(string(keys), `"namespace":"openbao"`, `"namespace":"other"`, 1))
			case "external-origin":
				b = []byte(strings.Replace(string(base), strings.Repeat("a", 32)+".r2.cloudflarestorage.com", "example.invalid", 1))
			case "invalid-key":
				k = object("Secret", "openbao", "vault-snapshot-r2", map[string]string{"access_key_id": "not-base64", "secret_access_key": "not-base64"})
			case "ambiguous-bucket":
				b = object("ConfigMap", "flux-system", "variables-base", map[string]string{"r2_endpoint": endpoint, "r2_bucket": "../other", "r2_recovery_bucket": "fixture-backups"})
			case "ambiguous-recovery-bucket":
				c = object("ConfigMap", "flux-system", "variables-cluster", map[string]string{"r2_recovery_bucket": "../other"})
			}
			snapshots, archives, err := backupTargets(b, c, s, k)
			valid := test == "complete" || test == "base-default"
			if (err == nil) != valid {
				t.Fatal("incorrect deployment-target verdict")
			}
			if !valid {
				return
			}
			// The cluster's recovery bucket wins over the base default, and the
			// snapshots use vault-snapshot-r2 while the archives keep the shared
			// bucket and the shared credential.
			if snapshots != (target{Endpoint: endpoint, Bucket: wantRecovery, AccessKey: strings.Repeat("b", 32), SecretKey: strings.Repeat("c", 64)}) ||
				archives != (target{Endpoint: endpoint, Bucket: "fixture-backups", AccessKey: strings.Repeat("d", 32), SecretKey: strings.Repeat("e", 64)}) {
				t.Fatal("the snapshot and archive targets do not follow the declared buckets and credentials")
			}
		})
	}
}

// TestFreshSnapshotRequiresCompletedReplacementJob rejects stale successful history.
func TestFreshSnapshotRequiresCompletedReplacementJob(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	job := map[string]any{"kind": "Job", "metadata": map[string]any{"name": "vault-snapshot-init", "namespace": "openbao"}, "spec": map[string]any{"activeDeadlineSeconds": 3600, "template": map[string]any{"spec": map[string]any{"serviceAccountName": "vault-snapshot", "automountServiceAccountToken": false, "volumes": []any{map[string]any{"name": "snapshots", "persistentVolumeClaim": map[string]any{"claimName": "vault-snapshots-recovery"}}}, "containers": []any{map[string]any{"name": "mirror", "image": mirrorImage, "env": []any{map[string]any{"name": "REQUIRE_REMOTE_SNAPSHOT", "value": "true"}}}}}}}, "status": map[string]any{"startTime": now.Add(-time.Minute).Format(time.RFC3339), "completionTime": now.Format(time.RFC3339), "succeeded": 1, "conditions": []any{map[string]string{"type": "Complete", "status": "True"}}}}
	b, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []string{"complete", "complete-v2", "old-volume", "foreign-v2", "incomplete", "old-success", "missing-time", "automatic-token"} {
		t.Run(test, func(t *testing.T) {
			var v map[string]any
			if json.Unmarshal(b, &v) != nil {
				t.Fatal("invalid fixture")
			}
			status := v["status"].(map[string]any)
			pod := v["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
			claim := pod["volumes"].([]any)[0].(map[string]any)["persistentVolumeClaim"].(map[string]any)
			switch test {
			case "complete-v2":
				claim["claimName"] = "vault-snapshots-recovery-v2"
			case "old-volume":
				claim["claimName"] = "vault-snapshots"
			case "foreign-v2":
				claim["claimName"] = "vault-snapshots-foreign-v2"
			case "incomplete":
				delete(status, "conditions")
			case "old-success":
				status["startTime"] = now.Add(-48 * time.Hour).Format(time.RFC3339)
				status["completionTime"] = now.Add(-47 * time.Hour).Format(time.RFC3339)
			case "missing-time":
				delete(status, "completionTime")
			case "automatic-token":
				pod["automountServiceAccountToken"] = true
			}
			encoded, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = freshRecoveryWindow(encoded, now)
			if (err == nil) != (test == "complete" || test == "complete-v2") {
				t.Fatal("incorrect fresh-job verdict")
			}
		})
	}
}
