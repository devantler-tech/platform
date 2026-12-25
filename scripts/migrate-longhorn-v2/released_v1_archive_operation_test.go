package main

import (
	"strings"
	"testing"
)

func TestReleasedV1ArchiveConfirmationIsExact(t *testing.T) {
	env := dispatchFixture()
	env["LONGHORN_V2_OPERATION"] = releasedV1ArchiveOperation
	env["LONGHORN_V2_NODE"] = ""
	digest := strings.Repeat("a", 64)
	confirmation := releasedV1ArchiveOperation + ":" + detachedFixturePV + ":" + digest + ":prod-worker-1"
	env["LONGHORN_V2_CONFIRM"] = confirmation
	getenv := func(key string) string { return env[key] }
	got, err := authorizeReleasedV1Archive(getenv)
	if err != nil || got != (releasedV1ArchiveInput{PV: detachedFixturePV, Digest: digest, Node: "prod-worker-1"}) {
		t.Fatalf("the reviewed historical source confirmation was refused: %v", err)
	}
	env["LONGHORN_V2_OPERATION"] = releasedV1DatabaseArchiveOperation
	if _, err := authorizeReleasedV1Archive(getenv); err == nil {
		t.Fatal("the additional database scope accepted the Wedding operation confirmation")
	}
	env["LONGHORN_V2_CONFIRM"] = strings.Replace(confirmation, releasedV1ArchiveOperation, releasedV1DatabaseArchiveOperation, 1)
	got, err = authorizeReleasedV1Archive(getenv)
	if err != nil || !got.Database || got.PV != detachedFixturePV || got.Digest != digest || got.Node != "prod-worker-1" {
		t.Fatalf("the additional database archive did not bind its exact scope: %v", err)
	}
	env["LONGHORN_V2_OPERATION"] = releasedV1ArchiveOperation
	if _, err := authorizeReleasedV1Archive(getenv); err == nil {
		t.Fatal("the Wedding scope accepted the additional database confirmation")
	}
	for _, invalid := range []string{
		releasedV1ArchiveOperation,
		strings.Replace(confirmation, "prod-worker-1", "prod-controlplane-1", 1),
		strings.Replace(confirmation, digest, "00000", 1),
		confirmation + ":unexpected",
	} {
		env["LONGHORN_V2_CONFIRM"] = invalid
		if _, err := authorizeReleasedV1Archive(getenv); err == nil {
			t.Fatal("an incomplete or out-of-scope archive confirmation was accepted")
		}
	}
	env["LONGHORN_V2_CONFIRM"] = confirmation
	env["LONGHORN_V2_DATABASE"] = "wedding"
	if _, err := authorizeReleasedV1Archive(getenv); err == nil {
		t.Fatal("the archived volume operation accepted another workload selector")
	}
}
