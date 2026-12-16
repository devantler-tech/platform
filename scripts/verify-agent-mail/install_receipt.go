package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
)

const (
	installReceiptFormat      = "agent-mail-install-receipt-v1"
	replacementReceiptPurpose = "agent-mail-replacement-receipt-v1"
)

type installReceiptFacts struct {
	Rotation        string `json:"rotation"`
	Account         string `json:"account"`
	Predecessor     string `json:"predecessor"`
	Replacement     string `json:"replacement"`
	CurrentVersion  int64  `json:"currentVersion"`
	PendingVersion  int    `json:"pendingVersion"`
	RecipientSHA256 string `json:"recipientSha256"`
	ProducerSHA     string `json:"producerSha"`
	ProducerRun     string `json:"producerRun"`
}

type installReceiptExpectation struct {
	installReceiptFacts
	ReceiptKeySHA256 string `json:"receiptKeySha256"`
	replacementProof string
}

type installReceiptPayload struct {
	installReceiptFacts
	Format           string `json:"format"`
	ReplacementProof string `json:"replacementProof"`
}

type installReceiptVerificationInput struct {
	installReceiptExpectation
	ReplacementPassword string `json:"replacementPassword"`
}

type signedInstallReceipt struct {
	PublicKey []byte `json:"publicKey"`
	Payload   []byte `json:"payload"`
	Signature []byte `json:"signature"`
}

func installReceiptKey(raw []byte) (ed25519.PrivateKey, error) {
	raw = bytes.TrimSuffix(raw, []byte("\n"))
	if !fingerprintPattern.Match(raw) {
		return nil, errHandoff
	}
	var seed [ed25519.SeedSize]byte
	defer clear(seed[:])
	if _, err := hex.Decode(seed[:], raw); err != nil {
		return nil, errHandoff
	}
	return ed25519.NewKeyFromSeed(seed[:]), nil
}

func receiptKeyFingerprint(public ed25519.PublicKey) string {
	sum := sha256.Sum256(public)
	return hex.EncodeToString(sum[:])
}

func printReceiptKeyFingerprint(in io.Reader, out io.Writer) int {
	raw, err := readHandoff(in, 65)
	if err != nil {
		return 2
	}
	defer clear(raw)
	key, err := installReceiptKey(raw)
	if err != nil {
		return 2
	}
	defer clear(key)
	if _, err := fmt.Fprintln(out, receiptKeyFingerprint(key.Public().(ed25519.PublicKey))); err != nil {
		return 2
	}
	return 0
}

func emitInstallReceipt(out io.Writer, staged signedAgentCredential, key ed25519.PrivateKey) error {
	facts := installReceiptFacts{
		Rotation: staged.Rotation, Account: staged.Account, Predecessor: staged.Predecessor,
		Replacement: staged.Replacement, CurrentVersion: staged.CurrentVersion, PendingVersion: staged.PendingVersion,
		RecipientSHA256: staged.RecipientSHA256, ProducerSHA: staged.ProducerSHA, ProducerRun: staged.ProducerRun,
	}
	proof, err := rotationCredentialFingerprint(staged.Rotation, staged.Password, replacementReceiptPurpose)
	if err != nil {
		return errHandoff
	}
	payload, err := json.Marshal(installReceiptPayload{installReceiptFacts: facts, Format: installReceiptFormat, ReplacementProof: proof})
	if err != nil {
		return errHandoff
	}
	return json.NewEncoder(out).Encode(signedInstallReceipt{
		PublicKey: key.Public().(ed25519.PublicKey), Payload: payload, Signature: ed25519.Sign(key, payload),
	})
}

func verifyInstallReceipt(expected installReceiptExpectation, raw []byte) error {
	var receipt signedInstallReceipt
	if !expected.valid() || !fingerprintPattern.MatchString(expected.replacementProof) || decodeHandoff(raw, &receipt) != nil ||
		len(receipt.PublicKey) != ed25519.PublicKeySize || len(receipt.Signature) != ed25519.SignatureSize ||
		receiptKeyFingerprint(receipt.PublicKey) != expected.ReceiptKeySHA256 ||
		!ed25519.Verify(receipt.PublicKey, receipt.Payload, receipt.Signature) {
		return errHandoff
	}
	payload := installReceiptPayload{installReceiptFacts: installReceiptFacts{CurrentVersion: -1}}
	if decodeHandoff(receipt.Payload, &payload) != nil || payload.Format != installReceiptFormat ||
		payload.installReceiptFacts != expected.installReceiptFacts ||
		subtle.ConstantTimeCompare([]byte(payload.ReplacementProof), []byte(expected.replacementProof)) != 1 {
		return errHandoff
	}
	return nil
}

func (e installReceiptExpectation) valid() bool {
	return rotationIDPattern.MatchString(e.Rotation) && handoffIDPattern.MatchString(e.Account) &&
		handoffIDPattern.MatchString(e.Predecessor) && handoffIDPattern.MatchString(e.Replacement) &&
		e.Predecessor != e.Replacement && e.CurrentVersion >= 0 && e.CurrentVersion <= 4294967295 && e.PendingVersion == 1 &&
		fingerprintPattern.MatchString(e.RecipientSHA256) && fingerprintPattern.MatchString(e.ReceiptKeySHA256) &&
		handoffCommitPattern.MatchString(e.ProducerSHA) && handoffRunPattern.MatchString(e.ProducerRun)
}

func verifyInstallReceiptCommand(expectedFile string, in io.Reader, out io.Writer) int {
	input := installReceiptVerificationInput{
		installReceiptExpectation: installReceiptExpectation{installReceiptFacts: installReceiptFacts{CurrentVersion: -1}},
	}
	raw, err := readHandoffFile(expectedFile, 4096)
	defer clear(raw)
	if err != nil || decodeHandoff(raw, &input) != nil || !input.valid() || !appPasswordPattern.MatchString(input.ReplacementPassword) {
		_, _ = fmt.Fprintln(out, "AGENT_MAIL_RECEIPT=UNVERIFIED stage=expectation")
		return 2
	}
	input.replacementProof, err = rotationCredentialFingerprint(input.Rotation, input.ReplacementPassword, replacementReceiptPurpose)
	if err != nil {
		_, _ = fmt.Fprintln(out, "AGENT_MAIL_RECEIPT=UNVERIFIED stage=expectation")
		return 2
	}
	receipt, err := readHandoff(in, 8192)
	if err != nil || verifyInstallReceipt(input.installReceiptExpectation, receipt) != nil {
		_, _ = fmt.Fprintln(out, "AGENT_MAIL_RECEIPT=UNVERIFIED stage=signature-or-binding")
		return 2
	}
	if _, err := fmt.Fprintln(out, "AGENT_MAIL_RECEIPT=PASS"); err != nil {
		return 2
	}
	return 0
}
