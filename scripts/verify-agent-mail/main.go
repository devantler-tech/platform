// Command verify-agent-mail proves what the agents' mail account may do on the
// company mail server: submit to the maintainer, and nothing else. It reads the
// account's credential from the macOS Keychain at run time and prints verdicts
// only, never an address, a credential or a server reply.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	server = "mail.devantler.tech"
	port   = "465"
	// The Keychain item the maintainer creates once; its account is the agents'
	// address and its password the account's.
	keychainService = "devantler-tech-agent-mail"
	agentMailbox    = "agents@devantler.tech"
	maintainer      = "ned@devantler.tech"
	// example.com publishes a null MX, so nothing could be delivered there even
	// if the server wrongly accepted it.
	stranger = "nobody@example.com"
)

type credential struct{ address, password string }

// keychain reads the item through the system's own tool, which is the only
// program its access list names.
func keychain(ctx context.Context) (credential, error) {
	return readKeychainCredential(ctx, "")
}

func readKeychainCredential(ctx context.Context, requiredPath string) (credential, error) {
	refused := errors.New("keychain")
	// Match the single agent mailbox even when other accounts have items with
	// the same service name. Updating an item can change lookup order.
	args := []string{"find-generic-password", "-s", keychainService, "-a", agentMailbox}
	if requiredPath != "" {
		attributes, err := exec.CommandContext(ctx, "/usr/bin/security", args...).Output()
		header, _, _ := strings.Cut(string(attributes), "\n")
		if err != nil || header != fmt.Sprintf("keychain: %q", requiredPath) {
			return credential{}, refused
		}
	}
	args = append(args, "-w")
	if requiredPath != "" {
		args = append(args, requiredPath)
	}
	password, err := exec.CommandContext(ctx, "/usr/bin/security", args...).Output()
	if err != nil {
		return credential{}, refused
	}
	found := credential{agentMailbox, strings.TrimRight(string(password), "\r\n")}
	if len(found.password) < 16 {
		return credential{}, refused
	}
	return found, nil
}

// dialer opens one verified implicit-TLS connection to the submission port.
type dialer func(ctx context.Context) (net.Conn, error)

func submissionServer(ctx context.Context) (net.Conn, error) {
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: &tls.Config{ServerName: server, MinVersion: tls.VersionTLS12}}
	return d.DialContext(ctx, "tcp", net.JoinHostPort(server, port))
}

func main() {
	send := flag.Bool("send", false, "also submit one marked test message to the maintainer")
	requireAppPassword := flag.Bool("require-app-password", false, "require a Stalwart app password in the Keychain")
	install := flag.Bool("install-app-password", false, "verify and install a staged agent app password from stdin")
	fingerprint := flag.String("fingerprint-predecessor", "", "derive the current Keychain credential verifier for a fresh rotation ID")
	signedHandoff := flag.String("install-signed-handoff", "", "private directory holding the signed and encrypted agent handoff")
	approval := flag.String("rotation-approval", "", "locally retained approved rotation and protected producer")
	receiptExpectation := flag.String("verify-install-receipt", "", "approved host and pending record expected in a receipt on stdin")
	printReceiptKey := flag.Bool("print-receipt-key-fingerprint", false, "derive the public fingerprint of a temporary receipt seed from stdin")
	flag.Parse()
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
	defer stop()
	if *fingerprint != "" {
		if *receiptExpectation != "" || *printReceiptKey || *signedHandoff != "" || *approval != "" || *install || *send ||
			*requireAppPassword || flag.NArg() != 0 {
			fmt.Println("AGENT_MAIL_PREDECESSOR=UNVERIFIED stage=arguments")
			os.Exit(2)
		}
		os.Exit(writePredecessorFingerprint(ctx, *fingerprint, os.Stdout, keychain))
	}
	if *receiptExpectation != "" || *printReceiptKey {
		if (*receiptExpectation != "" && *printReceiptKey) || *signedHandoff != "" || *approval != "" || *install || *send ||
			*requireAppPassword || flag.NArg() != 0 {
			fmt.Println("AGENT_MAIL_RECEIPT=UNVERIFIED stage=arguments")
			os.Exit(2)
		}
		if *printReceiptKey {
			os.Exit(printReceiptKeyFingerprint(os.Stdin, os.Stdout))
		}
		os.Exit(verifyInstallReceiptCommand(*receiptExpectation, os.Stdin, os.Stdout))
	}
	if *signedHandoff != "" || *approval != "" {
		if *signedHandoff == "" || *approval == "" || *install || *send || *requireAppPassword || flag.NArg() != 0 {
			fmt.Println("AGENT_MAIL_INSTALL=UNVERIFIED stage=arguments")
			os.Exit(2)
		}
		os.Exit(installSignedOnHost(ctx, *approval, *signedHandoff, os.Stdin, os.Stdout))
	}
	if *install {
		if *send || flag.NArg() != 0 {
			fmt.Println("AGENT_MAIL_INSTALL=UNVERIFIED stage=arguments")
			os.Exit(2)
		}
		os.Exit(installOnHost(ctx, os.Stdin, os.Stdout))
	}
	account, err := keychain(ctx)
	if err != nil {
		fmt.Println("AGENT_MAIL=UNVERIFIED stage=keychain")
		os.Exit(2)
	}
	if *requireAppPassword && !strings.HasPrefix(account.password, "app_") {
		fmt.Println("AGENT_MAIL=UNVERIFIED stage=keychain-app-password")
		os.Exit(2)
	}
	os.Exit(run(ctx, submissionServer, account, *send, os.Stdout))
}

// run performs every check, each on a connection of its own, and reports all of
// them: a refusal that does not hold must not hide another. The test message goes
// out only when every check held, and sent says whether the server took it.
func run(ctx context.Context, open dialer, account credential, send bool, out io.Writer) int {
	type check struct {
		name  string
		prove func(*session) error
	}
	checks := []check{
		{"anonymous-relay", func(s *session) error { return anonymousRefused(s, account.address) }},
		{"maintainer-recipient", func(s *session) error { return recipientAccepted(s, account, maintainer) }},
		{"other-recipient", func(s *session) error { return recipientRefused(s, account, stranger) }},
		{"own-recipient", func(s *session) error { return recipientRefused(s, account, account.address) }},
		{"second-recipient", func(s *session) error { return secondRecipientRefused(s, account) }},
		{"other-sender", func(s *session) error { return senderRefused(s, account, maintainer) }},
	}
	failed, sent := false, false
	report := func(c check) (bool, error) {
		verdict, held := "VERIFIED", true
		if err := attempt(ctx, open, c.prove); err != nil {
			verdict, held, failed = "FAILED reason="+reason(err), false, true
		}
		_, err := fmt.Fprintf(out, "%s=%s\n", c.name, verdict)
		return held, err
	}
	for _, c := range checks {
		if _, err := report(c); err != nil {
			return 2
		}
	}
	if send && !failed {
		held, err := report(check{"test-message", func(s *session) error { return submitTest(s, account) }})
		if err != nil {
			return 2
		}
		sent = held
	}
	summary, code := "PASS", 0
	if failed {
		summary, code = "UNVERIFIED", 1
	}
	if _, err := fmt.Fprintf(out, "AGENT_MAIL=%s sent=%t\n", summary, sent); err != nil {
		return 2
	}
	return code
}

func attempt(ctx context.Context, open dialer, prove func(*session) error) error {
	s, err := connect(ctx, open)
	if err != nil {
		return err
	}
	defer s.close()
	return prove(s)
}
