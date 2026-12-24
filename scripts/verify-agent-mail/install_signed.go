package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
)

const (
	handoffFormat   = "agent-mail-handoff-v1"
	handoffProducer = "https://github.com/devantler-tech/platform/.github/workflows/rotate-agent-mail.yaml@refs/heads/main"
	handoffIssuer   = "https://token.actions.githubusercontent.com"
)

var (
	handoffIDPattern     = regexp.MustCompile(`^[a-z012379]{1,13}$`)
	handoffCommitPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
	handoffRunPattern    = regexp.MustCompile(`^[1-9][0-9]{0,20}$`)
	handoffPQIdentity    = regexp.MustCompile(`^AGE-SECRET-KEY-PQ-1[02-9AC-HJ-NP-Z]{1,200}$`)
	handoffPQRecipient   = regexp.MustCompile(`^age1pq1[02-9ac-hj-np-z]+$`)
	errHandoff           = errors.New("agent mail handoff refused")
)

type handoffBinding struct {
	Rotation         string `json:"rotation"`
	Account          string `json:"account"`
	Predecessor      string `json:"predecessor"`
	CurrentVersion   int64  `json:"currentVersion"`
	RecipientSHA256  string `json:"recipientSha256"`
	ReceiptKeySHA256 string `json:"receiptKeySha256"`
	ProducerSHA      string `json:"producerSha"`
	ProducerRun      string `json:"producerRun"`
}

type handoffApproval struct {
	handoffBinding
	PredecessorFingerprint string `json:"predecessorFingerprint"`
}

type signedAgentCredential struct {
	handoffBinding
	Format         string `json:"format"`
	PendingVersion int    `json:"pendingVersion"`
	Address        string `json:"address"`
	Replacement    string `json:"replacement"`
	Password       string `json:"password"`
}

type handoffTools struct {
	verify    func(context.Context, string, string, []byte) error
	recipient func(context.Context, []byte) ([]byte, error)
	decrypt   func(context.Context, []byte, []byte) ([]byte, error)
	install   func(context.Context, io.Reader, io.Writer) int
}

func installSignedOnHost(ctx context.Context, approval, dir string, in io.Reader, out io.Writer) int {
	tools := handoffTools{verifyHandoffSignature, handoffRecipient, decryptHandoff, installOnHost}
	return installSignedHandoff(ctx, approval, dir, in, out, tools)
}

func installSignedHandoff(ctx context.Context, approval, dir string, in io.Reader, out io.Writer, tools handoffTools) int {
	refuse := func(stage string) int {
		_, _ = fmt.Fprintf(out, "AGENT_MAIL_INSTALL=UNVERIFIED stage=%s\n", stage)
		return 2
	}

	expected := handoffApproval{handoffBinding: handoffBinding{CurrentVersion: -1}}
	raw, err := readHandoffFile(approval, 4096)
	if err != nil || decodeHandoff(raw, &expected) != nil || !expected.valid() {
		return refuse("approval")
	}
	ciphertext, err := readHandoffFile(filepath.Join(dir, "handoff.age"), 32768)
	if err != nil {
		return refuse("ciphertext")
	}
	bundle, err := filepath.Abs(filepath.Join(dir, "handoff.sigstore.json"))
	if err != nil {
		return refuse("signature")
	}
	status, err := os.Stat(bundle)
	if err != nil || !status.Mode().IsRegular() || status.Size() < 1 || status.Size() > 1048576 ||
		tools.verify(ctx, expected.ProducerSHA, bundle, ciphertext) != nil {
		return refuse("signature")
	}

	privateInput, err := readHandoff(in, 320)
	if err != nil {
		return refuse("recipient")
	}
	defer clear(privateInput)
	identity, seed, separated := bytes.Cut(bytes.TrimSuffix(privateInput, []byte("\n")), []byte("\n"))
	if !separated || !handoffPQIdentity.Match(identity) {
		return refuse("recipient")
	}
	receiptKey, err := installReceiptKey(seed)
	if err != nil {
		return refuse("receipt-key")
	}
	defer clear(receiptKey)
	if receiptKeyFingerprint(receiptKey.Public().(ed25519.PublicKey)) != expected.ReceiptKeySHA256 {
		return refuse("receipt-key")
	}
	public, err := tools.recipient(ctx, identity)
	public = bytes.TrimSuffix(public, []byte("\n"))
	digest := sha256.Sum256(public)
	if err != nil || len(public) != 1959 || !handoffPQRecipient.Match(public) || hex.EncodeToString(digest[:]) != expected.RecipientSHA256 {
		return refuse("recipient")
	}

	plaintext, err := tools.decrypt(ctx, identity, ciphertext)
	if err != nil {
		return refuse("decryption")
	}
	defer clear(plaintext)
	staged := signedAgentCredential{handoffBinding: handoffBinding{CurrentVersion: -1}}
	if decodeHandoff(plaintext, &staged) != nil || staged.Format != handoffFormat || staged.handoffBinding != expected.handoffBinding ||
		staged.PendingVersion != 1 || staged.Address != agentMailbox ||
		!handoffIDPattern.MatchString(staged.Replacement) || staged.Replacement == staged.Predecessor ||
		!appPasswordPattern.MatchString(staged.Password) {
		return refuse("binding")
	}
	installerInput := fmt.Appendf(nil, "%s\n%s\n%s\n", staged.Rotation, expected.PredecessorFingerprint, staged.Password)
	defer clear(installerInput)
	var installerVerdict bytes.Buffer
	if code := tools.install(ctx, bytes.NewReader(installerInput), &installerVerdict); code != 0 {
		_, _ = installerVerdict.WriteTo(out)
		return code
	}
	want := fmt.Sprintf("AGENT_MAIL_INSTALL=PASS rotation=%s sent=false\n", staged.Rotation)
	if installerVerdict.String() != want || emitInstallReceipt(out, staged, receiptKey) != nil {
		return refuse("install-receipt")
	}
	return 0
}

func (a handoffApproval) valid() bool {
	return rotationIDPattern.MatchString(a.Rotation) && handoffIDPattern.MatchString(a.Account) &&
		handoffIDPattern.MatchString(a.Predecessor) && a.CurrentVersion >= 0 && a.CurrentVersion <= 4294967295 &&
		fingerprintPattern.MatchString(a.RecipientSHA256) && fingerprintPattern.MatchString(a.PredecessorFingerprint) &&
		fingerprintPattern.MatchString(a.ReceiptKeySHA256) &&
		handoffCommitPattern.MatchString(a.ProducerSHA) && handoffRunPattern.MatchString(a.ProducerRun)
}

func decodeHandoff(raw []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(value) != nil || decoder.Decode(new(any)) != io.EOF {
		return errHandoff
	}
	return nil
}

func readHandoffFile(path string, limit int64) ([]byte, error) {
	expected, err := os.Lstat(path)
	if err != nil || !expected.Mode().IsRegular() || expected.Size() > limit {
		return nil, errHandoff
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errHandoff
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, expected) || info.Size() > limit {
		return nil, errHandoff
	}
	return readHandoff(f, limit)
}

func readHandoff(in io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(in, limit+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > limit {
		clear(raw)
		return nil, errHandoff
	}
	return raw, nil
}

func handoffCommand(ctx context.Context, program string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, program, args...)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	return command
}

func verifyHandoffSignature(ctx context.Context, source, bundle string, ciphertext []byte) error {
	command := handoffCommand(ctx, "cosign", "verify-blob", "--bundle", bundle,
		"--certificate-identity", handoffProducer, "--certificate-oidc-issuer", handoffIssuer,
		"--certificate-github-workflow-repository", "devantler-tech/platform",
		"--certificate-github-workflow-ref", "refs/heads/main",
		"--certificate-github-workflow-trigger", "workflow_dispatch",
		"--certificate-github-workflow-sha", source, "-")
	// Verify the same bytes passed to age, even if the input file changes.
	command.Stdin = bytes.NewReader(ciphertext)
	return command.Run()
}

func handoffRecipient(ctx context.Context, identity []byte) ([]byte, error) {
	command := handoffCommand(ctx, "age-keygen", "-y")
	command.Stdin = bytes.NewReader(identity)
	return handoffOutput(command, 4096)
}

func decryptHandoff(ctx context.Context, identity, ciphertext []byte) ([]byte, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, errHandoff
	}
	defer func() { _ = reader.Close() }()
	// The input is at most 256 bytes. Pass it on an anonymous descriptor and
	// use standard input for the exact ciphertext that passed verification.
	_, err = writer.Write(identity)
	if closeErr := writer.Close(); err != nil || closeErr != nil {
		return nil, errHandoff
	}
	command := handoffCommand(ctx, "age", "--decrypt", "--identity", "/dev/fd/3", "-")
	command.ExtraFiles = []*os.File{reader}
	command.Stdin = bytes.NewReader(ciphertext)
	return handoffOutput(command, 8192)
}

func handoffOutput(command *exec.Cmd, limit int64) ([]byte, error) {
	pipe, err := command.StdoutPipe()
	if err != nil {
		return nil, errHandoff
	}
	if err := command.Start(); err != nil {
		_ = pipe.Close()
		return nil, errHandoff
	}
	raw, readErr := readHandoff(pipe, limit)
	_ = pipe.Close()
	if waitErr := command.Wait(); readErr != nil || waitErr != nil {
		clear(raw)
		return nil, errHandoff
	}
	return raw, nil
}
