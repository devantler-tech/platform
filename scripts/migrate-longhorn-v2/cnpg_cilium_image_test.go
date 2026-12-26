package main

import (
	"strings"
	"testing"
)

// TestRecoveryCiliumAgentCannotUseAnUnpublishedRuntimeDigest binds the executable release.
func TestRecoveryCiliumAgentCannotUseAnUnpublishedRuntimeDigest(t *testing.T) {
	agent, ds, node := recoveryAgentFixture()
	value(agent, "status", "containerStatuses").([]any)[0].(object)["imageID"] = "quay.io/cilium/cilium@sha256:" + strings.Repeat("f", 64)
	if _, err := bindRecoveryCiliumAgent(agent, ds, node); err == nil {
		t.Fatal("unpublished Cilium executable accepted")
	}
}

func TestRecoveryCiliumAgentBindsPublishedArchitecture(t *testing.T) {
	for _, tc := range []struct {
		name, os, arch, digest string
		valid                  bool
	}{
		{"index amd64", "linux", "amd64", recoveryAgentIndex, true},
		{"index arm64", "linux", "arm64", recoveryAgentIndex, true},
		{"child amd64", "linux", "amd64", "sha256:516fe85eea284bf84b52e164afe37dc867276c96153d9b532c6989ecf5cd8e37", true},
		{"child arm64", "linux", "arm64", "sha256:b0e4bb265560019358c3615300a070686b3e19ad3ff7493ce3d654de3a0f3fe4", true},
		{"wrong child architecture", "linux", "amd64", "sha256:b0e4bb265560019358c3615300a070686b3e19ad3ff7493ce3d654de3a0f3fe4", false},
		{"unknown architecture", "linux", "riscv64", recoveryAgentIndex, false},
		{"missing architecture", "linux", "", recoveryAgentIndex, false},
		{"wrong operating system", "windows", "amd64", recoveryAgentIndex, false},
		{"unpublished digest", "linux", "amd64", "sha256:" + strings.Repeat("f", 64), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent, ds, node := recoveryAgentFixture()
			info := value(node, "status", "nodeInfo").(object)
			info["operatingSystem"], info["architecture"] = tc.os, tc.arch
			value(agent, "status", "containerStatuses").([]any)[0].(object)["imageID"] = "quay.io/cilium/cilium@" + tc.digest
			_, err := bindRecoveryCiliumAgent(agent, ds, node)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
		})
	}
}

func TestRecoveryCiliumAgentRejectsMatchingUnpublishedDeclarations(t *testing.T) {
	agent, ds, node := recoveryAgentFixture()
	for _, raw := range []any{value(agent, "spec", "containers"), value(ds, "spec", "template", "spec", "containers")} {
		raw.([]any)[0].(object)["image"] = "quay.io/cilium/cilium:v1.20.6@sha256:" + strings.Repeat("f", 64)
	}
	if _, err := bindRecoveryCiliumAgent(agent, ds, node); err == nil {
		t.Fatal("matching unpublished Pod and DaemonSet accepted")
	}
}
