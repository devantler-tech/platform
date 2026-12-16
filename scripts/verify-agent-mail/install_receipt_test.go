package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProtectedReceiptVerifierPinsHostAndPendingRecord(t *testing.T) {
	const seed = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
	key, err := installReceiptKey([]byte(seed))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	public, other, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(other)
	staged := signedAgentCredential{
		handoffApproval: handoffApproval{
			Rotation: strings.Repeat("a", 32), Account: "agent", Predecessor: "old1", CurrentVersion: 4,
			RecipientSHA256: strings.Repeat("b", 64), ProducerSHA: strings.Repeat("c", 40), ProducerRun: "49124556",
		},
		Address: agentMailbox, Replacement: "new1", Password: "app_fixture_replacement", PendingVersion: 1,
	}
	expected := installReceiptExpectation{
		installReceiptFacts: installReceiptFacts{
			Rotation: staged.Rotation, Account: "agent", Predecessor: "old1", Replacement: "new1",
			CurrentVersion: 4, PendingVersion: 1, RecipientSHA256: staged.RecipientSHA256,
			ProducerSHA: staged.ProducerSHA, ProducerRun: staged.ProducerRun,
		},
		ReceiptKeySHA256: receiptKeyFingerprint(key.Public().(ed25519.PublicKey)),
	}
	expected.replacementProof, err = rotationCredentialFingerprint(staged.Rotation, staged.Password, replacementReceiptPurpose)
	if err != nil {
		t.Fatal(err)
	}
	var fingerprint bytes.Buffer
	if printReceiptKeyFingerprint(strings.NewReader(seed+"\n"), &fingerprint) != 0 ||
		fingerprint.String() != expected.ReceiptKeySHA256+"\n" {
		t.Fatal("the preparation command must emit only the approved public-key fingerprint")
	}
	var valid bytes.Buffer
	if emitInstallReceipt(&valid, staged, key) != nil || verifyInstallReceipt(expected, valid.Bytes()) != nil {
		t.Fatal("the correct host receipt did not pass the protected verification")
	}
	var decoded signedInstallReceipt
	if json.Unmarshal(valid.Bytes(), &decoded) != nil ||
		bytes.Contains(decoded.Payload, []byte(staged.Password)) || bytes.Contains(decoded.Payload, []byte(seed)) ||
		strings.Contains(valid.String(), staged.Password) || strings.Contains(valid.String(), seed) {
		t.Fatal("a receipt must contain no app password or private signing key")
	}
	expectedInput := installReceiptVerificationInput{installReceiptExpectation: expected, ReplacementPassword: staged.Password}
	expectedJSON, err := json.Marshal(expectedInput)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "approved-pending-record.json")
	if err := os.WriteFile(path, expectedJSON, 0600); err != nil {
		t.Fatal(err)
	}
	var verdict bytes.Buffer
	if verifyInstallReceiptCommand(path, bytes.NewReader(valid.Bytes()), &verdict) != 0 ||
		verdict.String() != "AGENT_MAIL_RECEIPT=PASS\n" {
		t.Fatal("the protected command did not recognize the authenticated proof")
	}
	expectedInput.ReplacementPassword = "app_fixture_different_credential"
	otherJSON, err := json.Marshal(expectedInput)
	if err != nil || os.WriteFile(path, otherJSON, 0600) != nil {
		t.Fatal("write a disposable expectation for a different password")
	}
	verdict.Reset()
	if verifyInstallReceiptCommand(path, bytes.NewReader(valid.Bytes()), &verdict) != 2 ||
		verdict.String() != "AGENT_MAIL_RECEIPT=UNVERIFIED stage=signature-or-binding\n" {
		t.Fatal("the protected verifier accepted a receipt for a different password with the same IDs")
	}

	for _, tt := range []struct {
		name        string
		changeProof func(*signedInstallReceipt)
		changeWant  func(*installReceiptExpectation)
	}{
		{name: "tampered payload", changeProof: func(p *signedInstallReceipt) { p.Payload[4] ^= 1 }},
		{name: "malformed key", changeProof: func(p *signedInstallReceipt) { p.PublicKey = []byte{1} }},
		{name: "replaced signature", changeProof: func(p *signedInstallReceipt) { p.Signature[0] ^= 1 }},
		{name: "valid signature from an unrelated host", changeProof: func(p *signedInstallReceipt) {
			p.PublicKey, p.Signature = public, ed25519.Sign(other, p.Payload)
		}},
		{name: "replay after promotion", changeWant: func(e *installReceiptExpectation) { e.CurrentVersion++ }},
		{name: "wrong pending record", changeWant: func(e *installReceiptExpectation) { e.PendingVersion++ }},
		{name: "wrong replacement", changeWant: func(e *installReceiptExpectation) { e.Replacement = "new2" }},
		{name: "wrong producer dispatch", changeWant: func(e *installReceiptExpectation) { e.ProducerRun = "49124557" }},
		{name: "wrong ephemeral recipient", changeWant: func(e *installReceiptExpectation) { e.RecipientSHA256 = strings.Repeat("d", 64) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var proof signedInstallReceipt
			if json.Unmarshal(valid.Bytes(), &proof) != nil {
				t.Fatal("decode the test receipt")
			}
			want := expected
			if tt.changeProof != nil {
				tt.changeProof(&proof)
			}
			if tt.changeWant != nil {
				tt.changeWant(&want)
			}
			raw, err := json.Marshal(proof)
			if err != nil || verifyInstallReceipt(want, raw) == nil {
				t.Fatal("the protected verifier accepted a receipt outside the approved rotation")
			}
		})
	}
}
