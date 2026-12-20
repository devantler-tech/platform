package main

import (
	"context"
	"errors"
	"io"
	"net"
	stdsmtp "net/smtp"
	"net/textproto"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-smtp"
)

const (
	fixtureRecipient = "recipient@example.invalid"
	fixtureBlindCopy = "blind-copy@example.invalid"
	fixtureMessage   = "From: Devantler Tech <no-reply@devantler.tech>\r\nReturn-Path: no-reply@devantler.tech\r\n" +
		"To: <recipient@example.invalid>\r\nCc: \r\nSubject: fixture\r\n\r\nFictional identity notice.\r\n"
)

func TestLoopbackSMTPSubmitsTheOriginalMessage(t *testing.T) {
	type submitted struct {
		to   []string
		data string
	}
	messages := make(chan submitted, 1)
	client := smtpFixture(t, func(_ context.Context, to []string, data []byte) error {
		messages <- submitted{to: slices.Clone(to), data: string(data)}
		return nil
	})
	if ok, _ := client.Extension("AUTH"); ok {
		t.Fatal("the loopback listener must not advertise login credentials")
	}
	want := []string{fixtureRecipient, fixtureBlindCopy}
	if err := sendFixtureMessage(client, fixtureMessage, want...); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-messages:
		if !slices.Equal(got.to, want) || got.data != fixtureMessage {
			t.Fatal("the submitted envelope or MIME message changed")
		}
	default:
		t.Fatal("SMTP acknowledged the message without a delivery")
	}
}

func TestLoopbackSMTPConfinesTheSenderAndEnvelope(t *testing.T) {
	client := smtpFixture(t, func(context.Context, []string, []byte) error {
		t.Error("an invalid message reached SES")
		return nil
	})
	checkSMTPCode(t, client.Mail("different@example.invalid"), 553)
	if err := client.Mail(senderAddress); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		if err := client.Rcpt(fixtureRecipient); err != nil {
			t.Fatal(err)
		}
	}
	checkSMTPCode(t, client.Rcpt("another@example.invalid"), 452)
	if err := client.Reset(); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{
		strings.Replace(fixtureMessage, senderAddress, "different@example.invalid", 1),
		strings.Replace(fixtureMessage, "Return-Path: "+senderAddress, "Return-Path: different@example.invalid", 1),
		"Bcc: different@example.invalid\r\n" + fixtureMessage,
	} {
		checkSMTPCode(t, sendFixtureMessage(client, invalid, fixtureRecipient), 554)
	}
}

func TestLoopbackSMTPReturnsOnlySanitizedDeliveryStatus(t *testing.T) {
	client := smtpFixture(t, func(context.Context, []string, []byte) error {
		return &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "provider acceptance unavailable"}
	})
	err := sendFixtureMessage(client, fixtureMessage, fixtureRecipient)
	reply := checkSMTPCode(t, err, 451)
	if reply.Msg != "4.3.0 provider acceptance unavailable" {
		t.Fatal("SMTP did not preserve the provider's sanitized temporary outcome")
	}
}

func smtpFixture(t *testing.T, deliver deliveryFunc) *stdsmtp.Client {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := newSMTPServer(deliver)
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		if err := server.Close(); err != nil && !errors.Is(err, smtp.ErrServerClosed) {
			t.Error(err)
		}
		if err := <-done; err != nil && !errors.Is(err, smtp.ErrServerClosed) {
			t.Error(err)
		}
	})
	client, err := stdsmtp.Dial(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func sendFixtureMessage(client *stdsmtp.Client, message string, recipients ...string) error {
	if err := client.Mail(senderAddress); err != nil {
		return err
	}
	for _, recipient := range recipients {
		if err := client.Rcpt(recipient); err != nil {
			return err
		}
	}
	data, err := client.Data()
	if err != nil {
		return err
	}
	_, writeErr := io.WriteString(data, message)
	return errors.Join(writeErr, data.Close())
}

func checkSMTPCode(t *testing.T, err error, code int) *textproto.Error {
	t.Helper()
	var response *textproto.Error
	if !errors.As(err, &response) || response.Code != code {
		t.Fatalf("SMTP reply did not have code %d: %v", code, err)
	}
	return response
}
