package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

const (
	fixtureProbeSender = "relay-fixture@example.test"
	fixtureMessageID   = "ses-reply.fixture-1"
)

func TestProbeRecordsOnlyAcceptedCurrentCandidate(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name        string
		sender      string
		predecessor string
		messageID   string
		reject      bool
		wantSend    bool
		wantReceipt bool
	}{
		{"accepted", fixtureProbeSender, fixtureKey, fixtureMessageID, false, true, true},
		{"rejected", fixtureProbeSender, fixtureKey, "", true, true, false},
		{"malformed reply", fixtureProbeSender, fixtureKey, "invalid response with spaces", false, true, false},
		{"wrong predecessor", fixtureProbeSender, "stale", "", false, false, false},
		{"invalid sender", "Display <relay-fixture@example.test>", fixtureKey, "", false, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			journal := &memoryJournal{version: 2, value: fixtureCandidate()}
			keys := &fixtureIssuer{t: t, journal: journal, creations: 1}
			config := relayConfig{iamUser: fixtureUser, region: candidateRegion}
			sends := 0
			send := func(_ context.Context, candidate relayCandidate, sender string) (string, error) {
				sends++
				if candidate != fixtureCandidate() || sender != fixtureProbeSender {
					t.Error("attempted to probe a different candidate or sender")
				}
				if test.reject {
					return "", errors.New("fixture SMTP submission refused")
				}
				return test.messageID, nil
			}
			err := probe(t.Context(), keys, journal, config, test.predecessor, test.sender, send)
			if (err == nil) != test.wantReceipt || (sends == 1) != test.wantSend {
				t.Fatal("probe stage or outcome differed from the eligible candidate")
			}
			record, version, err := journal.read(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !test.wantReceipt {
				if record != fixtureCandidate() || version != 2 {
					t.Fatal("a failed check changed the staged candidate")
				}
				return
			}
			if version != 3 || record.Phase != probedKey || record.SMTP.MessageID != fixtureMessageID ||
				record.SMTP.Sender != fixtureProbeSender || record.SMTP.AcceptedAt.IsZero() {
				t.Fatal("expected an acceptance receipt for the exact staged candidate")
			}
			if err := probe(t.Context(), keys, journal, config, fixtureKey, fixtureProbeSender, send); err != nil || sends != 1 {
				t.Fatal("replaying a verified candidate sent another message")
			}
			if err := probe(t.Context(), keys, journal, config, fixtureKey, "other@example.test", send); err == nil || sends != 1 {
				t.Fatal("reused the receipt for a different sender")
			}
		})
	}
}

func fixtureCandidate() relayCandidate {
	return relayCandidate{
		Phase: stagedKey, Region: candidateRegion, User: fixtureUser, Predecessor: fixtureKey,
		Username: candidateUsername, Password: candidatePassword,
	}
}

func TestSMTPProbeUsesSTARTTLSAndOnlyTheSimulator(t *testing.T) {
	t.Parallel()

	certificate := httptest.NewTLSServer(http.NotFoundHandler())
	defer certificate.Close()
	roots := x509.NewCertPool()
	roots.AddCert(certificate.Certificate())

	for _, test := range []struct {
		name            string
		tls             bool
		serverName      string
		reply           string
		expectPublished bool
	}{
		{"authenticated simulator send", true, "example.com", "Ok " + fixtureMessageID, true},
		{"unidentified response", true, "example.com", "Ok", false},
		{"missing STARTTLS", false, "example.com", "", false},
		{"wrong certificate name", true, "untrusted.example", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := &probeFixtureSession{t: t, reply: test.reply}
			server := smtp.NewServer(smtp.BackendFunc(func(*smtp.Conn) (smtp.Session, error) { return session, nil }))
			server.Domain = "mail.example.test"
			if test.tls {
				server.TLSConfig = certificate.TLS.Clone()
			}
			server.ReadTimeout = 2 * time.Second
			server.WriteTimeout = 2 * time.Second
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- server.Serve(listener) }()
			t.Cleanup(func() {
				if err := server.Close(); err != nil {
					t.Error(err)
				}
				if err := <-done; err != nil {
					t.Error(err)
				}
			})
			connection, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			clientTLS := &tls.Config{ServerName: test.serverName, RootCAs: roots, MinVersion: tls.VersionTLS12}
			id, err := submitProbe(t.Context(), connection, clientTLS, fixtureCandidate(), fixtureProbeSender)
			if (err == nil) != test.expectPublished || (test.expectPublished && id != fixtureMessageID) {
				t.Fatal("SMTP acceptance differed from the verified TLS session and receipt")
			}
		})
	}
}

type probeFixtureSession struct {
	t     *testing.T
	reply string
}

func (s *probeFixtureSession) Reset()                   {}
func (s *probeFixtureSession) Logout() error            { return nil }
func (s *probeFixtureSession) AuthMechanisms() []string { return []string{sasl.Plain} }
func (s *probeFixtureSession) Auth(mech string) (sasl.Server, error) {
	if mech != sasl.Plain {
		return nil, errors.New("unexpected SMTP authentication mechanism")
	}
	return sasl.NewPlainServer(func(authz, user, password string) error {
		if authz != "" || user != candidateUsername || password != candidatePassword {
			s.t.Error("SMTP did not authenticate with the staged credential")
			return errors.New("unexpected SMTP credential")
		}
		return nil
	}), nil
}

func (s *probeFixtureSession) Mail(from string, _ *smtp.MailOptions) error {
	if from != fixtureProbeSender {
		s.t.Error("unexpected envelope sender")
	}
	return nil
}

func (s *probeFixtureSession) Rcpt(to string, _ *smtp.RcptOptions) error {
	if to != simulatorRecipient {
		s.t.Error("probe reached a recipient outside the mailbox simulator")
	}
	return nil
}

func (s *probeFixtureSession) Data(reader io.Reader) error {
	raw, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	message := string(raw)
	if !strings.Contains(message, "To: "+simulatorRecipient+"\r\n") || strings.Contains(message, candidatePassword) ||
		strings.Contains(message, candidateUsername) {
		s.t.Error("probe message did not preserve the simulator destination and credential boundary")
	}
	return &smtp.SMTPError{Code: 250, EnhancedCode: smtp.NoEnhancedCode, Message: s.reply}
}
