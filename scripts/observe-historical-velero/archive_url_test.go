package main

import (
	"strings"
	"testing"
	"time"
)

func TestArchiveCapabilityBoundToObject(t *testing.T) {
	now := time.Date(2026, 12, 14, 23, 30, 0, 0, time.UTC)
	host := "https://storage.example"
	object := host + "/test-bucket/recovery/velero/backups/fixture/fixture.tar.gz"
	query := "?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=fixture&X-Amz-Date=20261214T233000Z&X-Amz-Expires=600&X-Amz-SignedHeaders=host&X-Amz-Signature=" + strings.Repeat("a", 64)
	if _, err := approvedArchiveURL(object+query, host, "test-bucket", "recovery/velero", "fixture", "BackupContents", now); err != nil {
		t.Fatal(err)
	}
	meta := strings.Replace(object, ".tar.gz", "-volumeinfo.json.gz", 1)
	if _, err := approvedArchiveURL(meta+query, host, "test-bucket", "recovery/velero", "fixture", "BackupVolumeInfos", now); err != nil {
		t.Fatal(err)
	}
	tests := map[string]string{
		"other origin":    strings.Replace(object, "storage.example", "elsewhere.example", 1) + query,
		"user info":       strings.Replace(object, "https://", "https://user@", 1) + query,
		"other key":       strings.Replace(object, "fixture.tar.gz", "other.tar.gz", 1) + query,
		"encoded path":    strings.Replace(object, "/fixture/", "/%66ixture/", 1) + query,
		"repeated expiry": object + query + "&X-Amz-Expires=1",
		"overlong expiry": object + strings.Replace(query, "Expires=600", "Expires=601", 1),
		"expired":         object + strings.Replace(query, "233000Z", "230000Z", 1),
		"unsigned":        object,
		"plaintext":       strings.Replace(object, "https://", "http://", 1) + query,
	}
	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := approvedArchiveURL(raw, host, "test-bucket", "recovery/velero", "fixture", "BackupContents", now); err == nil {
				t.Fatal("out-of-scope download capability was accepted")
			}
		})
	}
}
