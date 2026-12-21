package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/mail"
	"time"

	"github.com/emersion/go-smtp"
)

const (
	maxMessageBytes = 10 << 20
	deliveryTimeout = 15 * time.Second
)

type deliveryFunc func(ctx context.Context, recipients []string, raw []byte) error

type submission struct {
	deliver    deliveryFunc
	recipients []string
}

func newSMTPServer(deliver deliveryFunc) *smtp.Server {
	server := smtp.NewServer(smtp.BackendFunc(func(*smtp.Conn) (smtp.Session, error) {
		return &submission{deliver: deliver}, nil
	}))
	server.Domain = "localhost"
	server.MaxRecipients = 50
	server.MaxMessageBytes = maxMessageBytes
	server.ReadTimeout = 25 * time.Second
	server.WriteTimeout = 25 * time.Second
	// Protocol diagnostics can include private notification inputs.
	server.ErrorLog = log.New(io.Discard, "", 0)
	return server
}

func (s *submission) Mail(from string, _ *smtp.MailOptions) error {
	s.Reset()
	if from != senderAddress {
		return &smtp.SMTPError{Code: 553, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "sender refused"}
	}
	return nil
}

func (s *submission) Rcpt(to string, _ *smtp.RcptOptions) error {
	recipient, err := mail.ParseAddress(to)
	if err != nil || recipient.Name != "" || recipient.Address != to {
		return &smtp.SMTPError{Code: 553, EnhancedCode: smtp.EnhancedCode{5, 1, 3}, Message: "recipient refused"}
	}
	s.recipients = append(s.recipients, recipient.Address)
	return nil
}

func (s *submission) Data(r io.Reader) error {
	raw, err := io.ReadAll(io.LimitReader(r, maxMessageBytes+1))
	if len(raw) > maxMessageBytes || errors.Is(err, smtp.ErrDataTooLarge) {
		return &smtp.SMTPError{Code: 552, EnhancedCode: smtp.EnhancedCode{5, 3, 4}, Message: "message too large"}
	}
	if err != nil {
		return &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "message incomplete"}
	}
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil || len(s.recipients) == 0 || !matchesAddress(message.Header["From"], senderAddress) {
		return &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 6, 0}, Message: "message headers refused"}
	}
	if path := message.Header["Return-Path"]; len(path) != 0 && !matchesAddress(path, senderAddress) ||
		len(message.Header["Bcc"]) != 0 {
		return &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 6, 0}, Message: "message headers refused"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), deliveryTimeout)
	defer cancel()
	return s.deliver(ctx, s.recipients, raw)
}

func matchesAddress(headers []string, address string) bool {
	if len(headers) != 1 {
		return false
	}
	parsed, err := mail.ParseAddress(headers[0])
	return err == nil && parsed.Address == address
}

func (s *submission) Reset() { s.recipients = nil }

func (s *submission) Logout() error { return nil }
