package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

func TestAgentPasswordInstallation(t *testing.T) {
	const old = "app_fixture_old_credential"
	const next = "app_fixture_new_credential"
	const other = "app_fixture_other_credential"
	const rotation = "13c3fd4d48bd4a8f81b71008b986fdb1"
	const otherRotation = "23c3fd4d48bd4a8f81b71008b986fdb1"
	fingerprint, err := predecessorFingerprint(rotation, old)
	if err != nil {
		t.Fatal(err)
	}
	handoff := fmt.Sprintf("%s\n%s\n%s\n", rotation, fingerprint, next)
	oldFormat := fmt.Sprintf("%s\n%x\n%s\n", rotation, sha256.Sum256([]byte(old)), next)

	for _, tt := range []struct {
		name        string
		input       string
		initial     credential
		rejectSMTP  bool
		concurrent  bool
		ignoreWrite bool
		wantStage   string
		wantWrites  int
		wantStored  string
	}{
		{name: "verified", input: handoff, initial: credential{agentMailbox, old}, wantWrites: 1, wantStored: next},
		{name: "retry does not write again", input: handoff, initial: credential{agentMailbox, next}, wantStored: next},
		{name: "stale predecessor", input: handoff, initial: credential{agentMailbox, other}, wantStage: "stale-handoff", wantStored: other},
		{name: "previous fast hash format refused", input: oldFormat, initial: credential{agentMailbox, old}, wantStage: "stale-handoff", wantStored: old},
		{name: "verifier is bound to the exact rotation", input: strings.Replace(handoff, rotation, otherRotation, 1),
			initial: credential{agentMailbox, old}, wantStage: "stale-handoff", wantStored: old},
		{name: "different account", input: handoff, initial: credential{maintainer, old}, wantStage: "keychain", wantStored: old},
		{name: "submission refused", input: handoff, initial: credential{agentMailbox, old}, rejectSMTP: true, wantStage: "submission", wantStored: old},
		{name: "changed during verification", input: handoff, initial: credential{agentMailbox, old}, concurrent: true, wantStage: "keychain-changed", wantStored: other},
		{name: "silent update refusal", input: handoff, initial: credential{agentMailbox, old}, ignoreWrite: true, wantStage: "keychain-readback", wantWrites: 1, wantStored: old},
		{name: "extra command", input: handoff + "quit\n", initial: credential{agentMailbox, old}, wantStage: "handoff", wantStored: old},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stored := tt.initial
			writes := 0
			store := agentPasswordStore{
				read: func(context.Context) (credential, error) { return stored, nil },
				update: func(_ context.Context, password string) error {
					writes++
					if !tt.ignoreWrite {
						stored.password = password
					}
					return nil
				},
			}
			var output bytes.Buffer
			result := installAgentPassword(t.Context(), strings.NewReader(tt.input), &output, store, func(candidate credential) bool {
				if candidate != (credential{agentMailbox, next}) {
					t.Fatal("submission check received the wrong account")
				}
				if tt.concurrent {
					stored.password = other
				}
				return !tt.rejectSMTP
			})
			if writes != tt.wantWrites || stored.password != tt.wantStored {
				t.Fatal("unexpected Keychain write or final state")
			}
			if tt.wantStage == "" {
				if result != 0 || output.String() != "AGENT_MAIL_INSTALL=PASS rotation="+rotation+" sent=false\n" {
					t.Fatal("successful install did not return its exact host receipt")
				}
				return
			}
			if result != 2 || output.String() != "AGENT_MAIL_INSTALL=UNVERIFIED stage="+tt.wantStage+"\n" {
				t.Fatal("failed install did not return only its refusal stage")
			}
		})
	}
}

func TestPredecessorFingerprintReadsOnlyTheAgentCredential(t *testing.T) {
	const old = "app_fixture_old_credential"
	const rotation = "13c3fd4d48bd4a8f81b71008b986fdb1"
	want, err := predecessorFingerprint(rotation, old)
	if err != nil {
		t.Fatal(err)
	}
	var verdict bytes.Buffer
	if writePredecessorFingerprint(t.Context(), rotation, &verdict, func(context.Context) (credential, error) {
		return credential{agentMailbox, old}, nil
	}) != 0 || verdict.String() != want+"\n" {
		t.Fatal("the preparation command must return only the rotation's credential verifier")
	}
	verdict.Reset()
	if writePredecessorFingerprint(t.Context(), rotation, &verdict, func(context.Context) (credential, error) {
		return credential{maintainer, old}, nil
	}) != 2 || verdict.String() != "AGENT_MAIL_PREDECESSOR=UNVERIFIED stage=keychain\n" {
		t.Fatal("the preparation command touched the verifier of another mailbox")
	}
}
