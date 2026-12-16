package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type handoffIdentityReader struct {
	reader io.Reader
	read   bool
}

func (r *handoffIdentityReader) Read(buffer []byte) (int, error) {
	r.read = true
	return r.reader.Read(buffer)
}

func TestSignedHandoffIsBoundBeforeInstalling(t *testing.T) {
	const identity = "AGE-SECRET-KEY-PQ-1FXTURE9\n"
	seed := strings.Repeat("7", 64)
	privateKey, err := installReceiptKey([]byte(seed))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(privateKey)
	public := "age1pq1" + strings.Repeat("a", 1952)
	fingerprint := sha256.Sum256([]byte(public))
	approval := handoffApproval{
		handoffBinding: handoffBinding{
			Rotation: strings.Repeat("a", 32), Account: "agent", Predecessor: "old1", CurrentVersion: 0,
			RecipientSHA256:  hex.EncodeToString(fingerprint[:]),
			ReceiptKeySHA256: receiptKeyFingerprint(privateKey.Public().(ed25519.PublicKey)),
			ProducerSHA:      strings.Repeat("c", 40), ProducerRun: "49124556",
		},
		PredecessorFingerprint: strings.Repeat("b", 64),
	}
	for _, tt := range []struct {
		name, refusal                                string
		change                                       func(*signedAgentCredential)
		approvalInvalid, verifyFails, wrongRecipient bool
		decryptFails, replaceCipherFile, wrongKey    bool
		producerSuppliedPredecessorProof             bool
		refuseInstall, unprovenInstall               bool
		steps                                        []string
	}{
		{
			name: "exact signed bytes reach the installer", replaceCipherFile: true,
			steps: []string{"verify", "recipient", "decrypt", "install"},
		},
		{name: "invalid approval stops before signature checks", refusal: "approval", approvalInvalid: true},
		{
			name:    "an invalid signature stops before reading the private identity",
			refusal: "signature", verifyFails: true, steps: []string{"verify"},
		},
		{
			name: "different private identity stops before decrypting", refusal: "recipient",
			wrongRecipient: true, steps: []string{"verify", "recipient"},
		},
		{
			name: "different host receipt key stops before decrypting", refusal: "receipt-key",
			wrongKey: true, steps: []string{"verify"},
		},
		{
			name: "failed decryption stops before the installer", refusal: "decryption",
			decryptFails: true, steps: []string{"verify", "recipient", "decrypt"},
		},
		{
			name: "wrong producer run", refusal: "binding",
			change: func(s *signedAgentCredential) { s.ProducerRun = "49124557" },
		},
		{
			name: "wrong producer revision", refusal: "binding",
			change: func(s *signedAgentCredential) { s.ProducerSHA = strings.Repeat("d", 40) },
		},
		{
			name: "stale rotation", refusal: "binding",
			change: func(s *signedAgentCredential) { s.Rotation = strings.Repeat("d", 32) },
		},
		{
			name: "wrong current version", refusal: "binding",
			change: func(s *signedAgentCredential) { s.CurrentVersion = 2 },
		},
		{
			name: "modified pending record", refusal: "binding",
			change: func(s *signedAgentCredential) { s.PendingVersion = 2 },
		},
		{
			name: "wrong mailbox", refusal: "binding",
			change: func(s *signedAgentCredential) { s.Address = "other@example.test" },
		},
		{
			name: "replacement and predecessor match", refusal: "binding",
			change: func(s *signedAgentCredential) { s.Replacement = s.Predecessor },
		},
		{
			name: "producer cannot supply the predecessor proof", refusal: "binding", producerSuppliedPredecessorProof: true,
			steps: []string{"verify", "recipient", "decrypt"},
		},
		{
			name: "installer failure produces no receipt", refusal: "submission", refuseInstall: true,
			steps: []string{"verify", "recipient", "decrypt", "install"},
		},
		{
			name: "installer must positively report the exact rotation", refusal: "install-receipt", unprovenInstall: true,
			steps: []string{"verify", "recipient", "decrypt", "install"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			wantApproval := approval
			if tt.approvalInvalid {
				wantApproval.ProducerSHA = "main"
			}
			write := func(name string, data []byte) string {
				t.Helper()
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				return path
			}
			approvalJSON, err := json.Marshal(wantApproval)
			if err != nil {
				t.Fatal(err)
			}
			approvalPath := write("approved.json", approvalJSON)
			cipherPath := write("handoff.age", []byte("signed ciphertext"))
			bundlePath := write("handoff.sigstore.json", []byte("fixture bundle"))
			staged := signedAgentCredential{
				handoffBinding: approval.handoffBinding, Format: handoffFormat, PendingVersion: 1,
				Address: agentMailbox, Replacement: "new1", Password: "app_fixture_replacement",
			}
			if tt.change != nil {
				tt.change(&staged)
			}
			var visited []string
			tools := handoffTools{
				verify: func(_ context.Context, source, bundle string, cipher []byte) error {
					visited = append(visited, "verify")
					if source != approval.ProducerSHA || bundle != bundlePath || string(cipher) != "signed ciphertext" {
						t.Error("signature must use the approved producer and the original ciphertext")
					}
					if tt.replaceCipherFile {
						if err := os.WriteFile(cipherPath, []byte("tampered ciphertext"), 0600); err != nil {
							t.Error(err)
						}
					}
					if tt.verifyFails {
						return errHandoff
					}
					return nil
				},
				recipient: func(_ context.Context, received []byte) ([]byte, error) {
					visited = append(visited, "recipient")
					if string(received)+"\n" != identity {
						t.Error("recipient derivation changed the identity")
					}
					if tt.wrongRecipient {
						return []byte("age1pq1" + strings.Repeat("c", 1952) + "\n"), nil
					}
					return []byte(public + "\n"), nil
				},
				decrypt: func(_ context.Context, received, cipher []byte) ([]byte, error) {
					visited = append(visited, "decrypt")
					if string(received)+"\n" != identity || string(cipher) != "signed ciphertext" {
						t.Error("decryption must use the verified bytes and approved identity")
					}
					if tt.decryptFails {
						return nil, errHandoff
					}
					if tt.producerSuppliedPredecessorProof {
						return json.Marshal(struct {
							signedAgentCredential
							PredecessorFingerprint string `json:"predecessorFingerprint"`
						}{staged, approval.PredecessorFingerprint})
					}
					return json.Marshal(staged)
				},
				install: func(_ context.Context, in io.Reader, out io.Writer) int {
					visited = append(visited, "install")
					raw, err := io.ReadAll(in)
					want := approval.Rotation + "\n" + approval.PredecessorFingerprint + "\napp_fixture_replacement\n"
					if err != nil || string(raw) != want {
						t.Error("the installer must receive only the approved replacement")
					}
					if tt.refuseInstall {
						_, _ = io.WriteString(out, "AGENT_MAIL_INSTALL=UNVERIFIED stage=submission\n")
						return 2
					}
					if !tt.unprovenInstall {
						_, _ = io.WriteString(out, "AGENT_MAIL_INSTALL=PASS rotation="+approval.Rotation+" sent=false\n")
					}
					return 0
				},
			}
			var result bytes.Buffer
			privateInput := identity + seed + "\n"
			if tt.wrongKey {
				privateInput = identity + strings.Repeat("8", 64) + "\n"
			}
			input := &handoffIdentityReader{reader: strings.NewReader(privateInput)}
			code := installSignedHandoff(t.Context(), approvalPath, dir, input, &result, tools)
			wantSteps := tt.steps
			if tt.change != nil {
				wantSteps = []string{"verify", "recipient", "decrypt"}
			}
			if (code == 0) != (tt.refusal == "") || !reflect.DeepEqual(visited, wantSteps) ||
				strings.Contains(result.String(), staged.Password) || strings.Contains(result.String(), identity) {
				t.Fatal("unexpected signed handoff decision or installer call")
			}
			if tt.refusal != "" && result.String() != "AGENT_MAIL_INSTALL=UNVERIFIED stage="+tt.refusal+"\n" {
				t.Fatal("the refusal did not identify the failing stage")
			}
			if tt.refusal == "" {
				replacementProof, err := rotationCredentialFingerprint(approval.Rotation, staged.Password, replacementReceiptPurpose)
				if err != nil {
					t.Fatal(err)
				}
				expectation := installReceiptExpectation{
					installReceiptFacts: installReceiptFacts{
						Rotation: approval.Rotation, Account: "agent", Predecessor: "old1", Replacement: "new1",
						CurrentVersion: 0, PendingVersion: 1, RecipientSHA256: approval.RecipientSHA256,
						ProducerSHA: approval.ProducerSHA, ProducerRun: approval.ProducerRun,
					},
					ReceiptKeySHA256: approval.ReceiptKeySHA256,
					replacementProof: replacementProof,
				}
				if verifyInstallReceipt(expectation, result.Bytes()) != nil {
					t.Fatal("the installer did not produce an authenticated receipt for the exact pending record")
				}
			}
			if (tt.approvalInvalid || tt.verifyFails) && input.read {
				t.Fatal("an unauthenticated handoff read the ephemeral private identity")
			}
		})
	}
}

func TestSignedHandoffNativeAgeUsesAnonymousIdentity(t *testing.T) {
	if os.Getenv("AGENT_MAIL_NATIVE_AGE_TEST") != "1" {
		t.Skip("native custody test requires the reviewed post-quantum age binaries")
	}
	generate := exec.CommandContext(t.Context(), "age-keygen")
	raw, err := generate.Output()
	if err != nil {
		t.Fatal("generate a disposable post-quantum identity")
	}
	defer clear(raw)
	var identity []byte
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if handoffPQIdentity.Match(line) {
			identity = line
		}
	}
	public, err := handoffRecipient(t.Context(), identity)
	if err != nil || len(bytes.TrimSuffix(public, []byte("\n"))) != 1959 || !handoffPQRecipient.Match(bytes.TrimSuffix(public, []byte("\n"))) {
		t.Fatal("derive the exact native post-quantum recipient")
	}
	plaintext := []byte("disposable signed agent handoff")
	command := exec.CommandContext(t.Context(), "age", "--encrypt", "--recipient", strings.TrimSuffix(string(public), "\n"))
	command.Stdin = bytes.NewReader(plaintext)
	ciphertext, err := command.Output()
	if err != nil {
		t.Fatal("encrypt the disposable agent handoff")
	}
	decoded, err := decryptHandoff(t.Context(), identity, ciphertext)
	if err != nil || !bytes.Equal(plaintext, decoded) {
		t.Fatal("native age failed to read the private identity through the anonymous descriptor")
	}
}

func TestHandoffSignatureRequiresTheExactWorkflowAndRevision(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SIGSTORE_TEST_VARIABLE", "must not reach the verification child")
	program := `#!/bin/bash
set -euo pipefail
[[ $# == 16 && "$1" == verify-blob && "$2" == --bundle && "$3" == "private proof.json" ]]
[[ "$4" == --certificate-identity && "$5" == "https://github.com/devantler-tech/platform/.github/workflows/rotate-agent-mail.yaml@refs/heads/main" ]]
[[ "$6" == --certificate-oidc-issuer && "$7" == "https://token.actions.githubusercontent.com" ]]
[[ "$8" == --certificate-github-workflow-repository && "$9" == devantler-tech/platform ]]
[[ "${10}" == --certificate-github-workflow-ref && "${11}" == refs/heads/main ]]
[[ "${12}" == --certificate-github-workflow-trigger && "${13}" == workflow_dispatch ]]
[[ "${14}" == --certificate-github-workflow-sha && "${15}" == aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa && "${16}" == - ]]
[[ -z "${SIGSTORE_TEST_VARIABLE+x}" ]]
[[ $(cat) == "exact signed ciphertext" ]]
`
	if err := os.WriteFile(filepath.Join(dir, "cosign"), []byte(program), 0700); err != nil {
		t.Fatal(err)
	}
	if verifyHandoffSignature(t.Context(), strings.Repeat("a", 40), "private proof.json", []byte("exact signed ciphertext")) != nil {
		t.Fatal("Cosign did not receive the exact signed content and protected workflow identity constraints")
	}
}
