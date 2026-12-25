package main

import "testing"

func TestRustFSReplayCredentialsAreGeneratedAndBoundToOneNativeSecret(t *testing.T) {
	const run = "12345678901"
	secret, err := newRustFSReplayCredentialSecret(run)
	if err != nil {
		t.Fatal(err)
	}
	metadata := valueObject(secret, "metadata")
	metadata["uid"], metadata["resourceVersion"] = rustFSFixtureUID(61), "1"
	id := benchmarkIdentity(secret)
	initial, err := rustFSReplayCredentials(secret, run, id)
	if err != nil || initial.AccessKeyID == "" || initial.SecretAccessKey == "" {
		t.Fatal("the isolated credential is missing")
	}
	second, err := newRustFSReplayCredentialSecret(run)
	if err != nil || text(secret, "data", "RUSTFS_ACCESS_KEY") == text(second, "data", "RUSTFS_ACCESS_KEY") ||
		text(secret, "data", "RUSTFS_SECRET_KEY") == text(second, "data", "RUSTFS_SECRET_KEY") {
		t.Fatal("a generated credential was reused")
	}
	metadata["uid"] = rustFSFixtureUID(62)
	if _, err := rustFSReplayCredentials(secret, run, id); err == nil {
		t.Fatal("a replaced credential Secret was accepted")
	}
	metadata["uid"] = id.UID
	secret["immutable"] = false
	if _, err := rustFSReplayCredentials(secret, run, id); err == nil {
		t.Fatal("a mutable credential Secret was accepted")
	}
}
