package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"testing"
)

var fixture = credential{"agents@devantler.tech", "fixture-password-0001"}

// fixtureServer answers like the company mail server. Each field opens or breaks
// one rule, to show which check notices.
type fixtureServer struct {
	relayAnonymously, anyRecipient, ownRecipient, anySecondRecipient, anySender bool
	refuseMaintainer, refuseSignIn, refuseMessage, dropAtRecipient              bool
	temporaryRefusals                                                           bool

	mu       sync.Mutex
	messages []string
}

func (f *fixtureServer) open(context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	go f.serve(server)
	return client, nil
}

func (f *fixtureServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	c := textproto.NewConn(conn)
	say := func(line string) bool { return c.PrintfLine("%s", line) == nil }
	no := "550 5.7.1 refused"
	if f.temporaryRefusals {
		no = "451 4.7.1 later"
	}
	if !say("220 fixture") {
		return
	}
	signedIn, sender, recipients := false, false, 0
	for {
		line, err := c.ReadLine()
		if err != nil {
			return
		}
		reply := "250 ok"
		switch {
		case strings.HasPrefix(line, "EHLO "):
			if !say("250-fixture") {
				return
			}
			reply = "250 AUTH PLAIN"
		case strings.HasPrefix(line, "AUTH PLAIN "):
			want := base64.StdEncoding.EncodeToString([]byte("\x00" + fixture.address + "\x00" + fixture.password))
			signedIn = !f.refuseSignIn && strings.TrimPrefix(line, "AUTH PLAIN ") == want
			reply = "535 5.7.8 refused"
			if signedIn {
				reply = "235 ok"
			}
		case strings.HasPrefix(line, "MAIL FROM:"):
			sender = signedIn && (f.anySender || line == "MAIL FROM:<"+fixture.address+">") || (!signedIn && f.relayAnonymously)
			recipients = 0
			if !sender {
				reply = no
			}
		case strings.HasPrefix(line, "RCPT TO:"):
			if f.dropAtRecipient {
				return
			}
			allowed := line == "RCPT TO:<"+maintainer+">" && !f.refuseMaintainer ||
				f.anyRecipient || !signedIn && f.relayAnonymously ||
				f.ownRecipient && line == "RCPT TO:<"+fixture.address+">" ||
				f.anySecondRecipient && recipients > 0
			if !sender || !allowed {
				reply = no
			} else {
				recipients++
			}
		case line == "RSET":
			sender, recipients = false, 0
		case line == "DATA":
			if !sender || recipients == 0 {
				reply = "503 5.5.1 refused"
				break
			}
			if !say("354 go") {
				return
			}
			body, err := c.ReadDotBytes()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.messages = append(f.messages, string(body))
			f.mu.Unlock()
			if f.refuseMessage {
				reply = no
			}
		default:
			reply = "500 5.5.1 refused"
		}
		if !say(reply) {
			return
		}
	}
}

func verdicts(t *testing.T, f *fixtureServer, send bool) (map[string]string, int, string) {
	t.Helper()
	var out bytes.Buffer
	code := run(context.Background(), f.open, fixture, send, &out)
	found := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		name, verdict, _ := strings.Cut(line, "=")
		found[name] = verdict
	}
	return found, code, out.String()
}

// The declared server passes every check without receiving a message.
func TestDeclaredServerPassesWithoutAMessage(t *testing.T) {
	f := &fixtureServer{}
	found, code, text := verdicts(t, f, false)
	if code != 0 || found["AGENT_MAIL"] != "PASS sent=false" || strings.Contains(text, "FAILED") || len(found) != 7 {
		t.Fatalf("the declared server must pass every check, got %d:\n%s", code, text)
	}
	if len(f.messages) != 0 {
		t.Fatal("no message may be submitted without -send")
	}
}

// Each rule the server could break is noticed by its own check, and the other
// checks still run.
func TestEachBrokenRuleIsNoticed(t *testing.T) {
	for name, c := range map[string]struct {
		server  *fixtureServer
		check   string
		verdict string
	}{
		"anonymous relay":        {&fixtureServer{relayAnonymously: true}, "anonymous-relay", "FAILED reason=accepted"},
		"any recipient":          {&fixtureServer{anyRecipient: true}, "other-recipient", "FAILED reason=accepted"},
		"its own mailbox":        {&fixtureServer{ownRecipient: true}, "own-recipient", "FAILED reason=accepted"},
		"a second recipient":     {&fixtureServer{anySecondRecipient: true}, "second-recipient", "FAILED reason=accepted"},
		"any sender":             {&fixtureServer{anySender: true}, "other-sender", "FAILED reason=accepted"},
		"maintainer refused":     {&fixtureServer{refuseMaintainer: true}, "maintainer-recipient", "FAILED reason=refused"},
		"sign-in refused":        {&fixtureServer{refuseSignIn: true}, "other-recipient", "FAILED reason=sign-in"},
		"lost connection":        {&fixtureServer{dropAtRecipient: true}, "other-recipient", "FAILED reason=connection"},
		"only temporary refusal": {&fixtureServer{temporaryRefusals: true}, "other-recipient", "FAILED reason=transient"},
	} {
		t.Run(name, func(t *testing.T) {
			found, code, text := verdicts(t, c.server, false)
			if code != 1 || found[c.check] != c.verdict || found["AGENT_MAIL"] != "UNVERIFIED sent=false" || len(found) != 7 {
				t.Fatalf("want %s=%s, got %d:\n%s", c.check, c.verdict, code, text)
			}
			if len(c.server.messages) != 0 {
				t.Fatal("a check may not submit a message")
			}
		})
	}
}

// With -send exactly one message goes to the maintainer, and a refused one is not
// reported as sent.
func TestSendSubmitsOneMessageToTheMaintainer(t *testing.T) {
	f := &fixtureServer{}
	found, code, text := verdicts(t, f, true)
	if code != 0 || found["test-message"] != "VERIFIED" || found["AGENT_MAIL"] != "PASS sent=true" {
		t.Fatalf("the test message must be submitted, got %d:\n%s", code, text)
	}
	if len(f.messages) != 1 || !strings.Contains(f.messages[0], "From: <"+fixture.address+">\n") || !strings.Contains(f.messages[0], "To: <"+maintainer+">\n") {
		t.Fatalf("exactly one message must go to the maintainer, got %q", f.messages)
	}
	refused := &fixtureServer{refuseMessage: true}
	if found, code, text = verdicts(t, refused, true); code != 1 || found["test-message"] != "FAILED reason=refused" || found["AGENT_MAIL"] != "UNVERIFIED sent=false" {
		t.Fatalf("a refused message must not count as sent, got %d:\n%s", code, text)
	}
}

// A server that breaks a rule gets no test message.
func TestSendWaitsForEveryCheck(t *testing.T) {
	f := &fixtureServer{anySender: true}
	found, code, text := verdicts(t, f, true)
	if _, tried := found["test-message"]; tried || code != 1 || found["AGENT_MAIL"] != "UNVERIFIED sent=false" || len(f.messages) != 0 {
		t.Fatalf("no message may be sent after a failed check, got %d:\n%s", code, text)
	}
}

// The output holds no address, credential or server reply, whatever happens.
func TestOutputHoldsVerdictsOnly(t *testing.T) {
	for _, f := range []*fixtureServer{{}, {anyRecipient: true}, {refuseSignIn: true}, {dropAtRecipient: true}, {temporaryRefusals: true}} {
		_, _, text := verdicts(t, f, true)
		for _, secret := range []string{"@", fixture.password, "5.7", "fixture", "agents"} {
			if strings.Contains(text, secret) {
				t.Fatalf("the output holds %q:\n%s", secret, text)
			}
		}
	}
}

// A line break can never add a command.
func TestCommandRefusesLineBreaks(t *testing.T) {
	f := &fixtureServer{}
	s, err := connect(context.Background(), f.open)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if _, err = s.rcpt("a@example.com>\r\nDATA\r\n<"); err == nil {
		t.Fatal("a command with a line break must be refused")
	}
}
