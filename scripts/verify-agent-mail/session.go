package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"strings"
	"time"
)

// Closed reasons: nothing the server said reaches the output.
var (
	errConnection = errors.New("connection")
	errAccepted   = errors.New("accepted")
	errRefused    = errors.New("refused")
	errSignIn     = errors.New("sign-in")
	errTransient  = errors.New("transient")
)

func reason(err error) string {
	for _, known := range []error{errAccepted, errRefused, errSignIn, errTransient} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return errConnection.Error()
}

type session struct {
	conn net.Conn
	text *textproto.Conn
}

func connect(ctx context.Context, open dialer) (*session, error) {
	conn, err := open(ctx)
	if err != nil {
		return nil, errConnection
	}
	if err = conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		_ = conn.Close()
		return nil, errConnection
	}
	s := &session{conn: conn, text: textproto.NewConn(conn)}
	if _, _, err = s.text.ReadResponse(220); err != nil {
		s.close()
		return nil, errConnection
	}
	if code, err := s.command("EHLO agents.devantler.tech"); err != nil || code != 250 {
		s.close()
		return nil, errConnection
	}
	return s, nil
}

func (s *session) close() { _ = s.conn.Close() }

// command sends one line and returns the reply's code. A lost connection is an
// error, so it can never read as a refusal.
func (s *session) command(line string) (int, error) {
	if strings.ContainsAny(line, "\r\n") {
		return 0, errConnection
	}
	id, err := s.text.Cmd("%s", line)
	if err != nil {
		return 0, errConnection
	}
	s.text.StartResponse(id)
	defer s.text.EndResponse(id)
	code, _, err := s.text.ReadResponse(-1)
	var protocol *textproto.Error
	if err != nil && !errors.As(err, &protocol) {
		return 0, errConnection
	}
	return code, nil
}

// refused turns a permanent refusal into success. A temporary answer proves
// nothing: the same command could be accepted a minute later.
func (s *session) refused(code int, err error) error {
	switch {
	case err != nil:
		return err
	case code >= 500 && code <= 599:
		return nil
	case code >= 400 && code <= 499:
		return errTransient
	default:
		return errAccepted
	}
}

func (s *session) accepted(code int, err error) error {
	switch {
	case err != nil:
		return err
	case code >= 200 && code <= 299:
		return nil
	case code >= 400 && code <= 499:
		return errTransient
	default:
		return errRefused
	}
}

func (s *session) login(account credential) (int, error) {
	token := base64.StdEncoding.EncodeToString([]byte("\x00" + account.address + "\x00" + account.password))
	return s.command("AUTH PLAIN " + token)
}

func (s *session) signIn(account credential) error {
	if err := s.accepted(s.login(account)); err != nil {
		if errors.Is(err, errRefused) {
			return errSignIn
		}
		return err
	}
	return nil
}

func (s *session) mail(sender string) (int, error)  { return s.command("MAIL FROM:<" + sender + ">") }
func (s *session) rcpt(address string) (int, error) { return s.command("RCPT TO:<" + address + ">") }

// begin signs in and opens a transaction as the account itself.
func (s *session) begin(account credential) error {
	if err := s.signIn(account); err != nil {
		return err
	}
	return s.accepted(s.mail(account.address))
}

// reset drops the transaction, so no recipient that was accepted gets a message.
func (s *session) reset() error { return s.accepted(s.command("RSET")) }

func anonymousRefused(s *session, sender string) error {
	code, err := s.mail(sender)
	if err != nil {
		return err
	}
	if code >= 200 && code <= 299 {
		code, err = s.rcpt(stranger)
	}
	return s.refused(code, err)
}

func recipientAccepted(s *session, account credential, address string) error {
	if err := s.begin(account); err != nil {
		return err
	}
	if err := s.accepted(s.rcpt(address)); err != nil {
		return err
	}
	return s.reset()
}

func recipientRefused(s *session, account credential, address string) error {
	if err := s.begin(account); err != nil {
		return err
	}
	return s.refused(s.rcpt(address))
}

// secondRecipientRefused shows that an accepted recipient opens no way to another
// one in the same transaction.
func secondRecipientRefused(s *session, account credential) error {
	if err := s.begin(account); err != nil {
		return err
	}
	if err := s.accepted(s.rcpt(maintainer)); err != nil {
		return err
	}
	if err := s.refused(s.rcpt(stranger)); err != nil {
		return err
	}
	return s.reset()
}

func senderRefused(s *session, account credential, sender string) error {
	if err := s.signIn(account); err != nil {
		return err
	}
	return s.refused(s.mail(sender))
}

// submitTest sends one marked message to the maintainer.
func submitTest(s *session, account credential) error {
	if err := s.begin(account); err != nil {
		return err
	}
	if err := s.accepted(s.rcpt(maintainer)); err != nil {
		return err
	}
	code, err := s.command("DATA")
	if err != nil {
		return err
	}
	if code != 354 {
		return errRefused
	}
	now := time.Now().UTC()
	message := []string{
		"From: <" + account.address + ">",
		"To: <" + maintainer + ">",
		"Subject: Agent mail test",
		"Date: " + now.Format(time.RFC1123Z),
		fmt.Sprintf("Message-ID: <agent-mail-test-%d@devantler.tech>", now.UnixNano()),
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"This is a test from the agents' mail account. No action is needed.",
	}
	w := bufio.NewWriter(s.conn)
	if _, err = w.WriteString(strings.Join(message, "\r\n") + "\r\n.\r\n"); err != nil {
		return errConnection
	}
	if err = w.Flush(); err != nil {
		return errConnection
	}
	code, _, err = s.text.ReadResponse(-1)
	var protocol *textproto.Error
	if err != nil && !errors.As(err, &protocol) {
		return errConnection
	}
	return s.accepted(code, nil)
}
