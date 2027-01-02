package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/mail"
	"regexp"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

const (
	simulatorRecipient = "success@simulator.amazonses.com"
	messageIDPattern   = `[a-z0-9][a-z0-9._-]{0,255}`
)

var (
	sesRegion  = regexp.MustCompile(`^[a-z]{2}(?:-[a-z]+)+-[0-9]+$`)
	sesReply   = regexp.MustCompile(`(?i)^(?:2\.0\.0 )?ok (` + messageIDPattern + `)$`)
	sesReceipt = regexp.MustCompile(`(?i)^` + messageIDPattern + `$`)
)

type smtpProbeReceipt struct {
	Sender     string    `json:"sender"`
	MessageID  string    `json:"messageId"`
	AcceptedAt time.Time `json:"acceptedAt"`
}

func (r smtpProbeReceipt) valid(sender string) bool {
	return sender != "" && r.Sender == sender && sesReceipt.MatchString(r.MessageID) && !r.AcceptedAt.IsZero()
}

type smtpProbe func(context.Context, relayCandidate, string) (string, error)

func probe(ctx context.Context, keys relayKeyLister, journal relayCandidateJournal, config relayConfig,
	predecessor, sender string, send smtpProbe) error {
	address, err := mail.ParseAddress(sender)
	if err != nil || address.Address != sender || !sesRegion.MatchString(config.region) {
		return errors.New("relay probing requires a plain sender address and a supported SES region")
	}
	candidate, version, err := journal.read(ctx)
	if err != nil {
		return err
	}
	if version == 0 || !candidate.matches(config.iamUser, config.region, predecessor) {
		return errors.New("no staged SES candidate matches the current relay")
	}
	if err := verifyOverlap(ctx, keys, candidate); err != nil {
		return err
	}
	if candidate.Phase == probedKey {
		if !candidate.SMTP.valid(sender) {
			return errors.New("the recorded SES acceptance does not match the configured sender")
		}
		return nil
	}
	messageID, err := send(ctx, candidate, sender)
	if err != nil {
		return err
	}
	accepted := candidate
	accepted.Phase = probedKey
	accepted.SMTP = smtpProbeReceipt{Sender: sender, MessageID: messageID, AcceptedAt: time.Now().UTC()}
	if !accepted.SMTP.valid(sender) {
		return errors.New("SES did not return a usable SMTP acceptance receipt")
	}
	// A receipt is only valid for the candidate version that was submitted.
	return recordCandidate(ctx, journal, version, candidate, accepted)
}

func sendProbe(ctx context.Context, candidate relayCandidate, sender string) (string, error) {
	host := "email-smtp." + candidate.Region + ".amazonaws.com"
	connection, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(host, "587"))
	if err != nil {
		return "", errors.New("could not connect to the regional SES relay")
	}
	return submitProbe(ctx, connection, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}, candidate, sender)
}

func submitProbe(ctx context.Context, connection net.Conn, tlsConfig *tls.Config, candidate relayCandidate, sender string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	defer func() { _ = connection.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()

	client, err := smtp.NewClientStartTLS(connection, tlsConfig)
	if err != nil {
		return "", errors.New("could not establish verified STARTTLS for the SES probe")
	}
	if err := client.Auth(sasl.NewPlainClient("", candidate.Username, candidate.Password)); err != nil {
		return "", errors.New("SES refused the staged SMTP credential")
	}
	if err := client.Mail(sender, nil); err != nil {
		return "", errors.New("SES refused the configured probe sender")
	}
	if err := client.Rcpt(simulatorRecipient, nil); err != nil {
		return "", errors.New("SES refused the simulator recipient")
	}
	data, err := client.Data()
	if err != nil {
		return "", errors.New("SES did not accept the probe submission")
	}
	message := fmt.Sprintf("From: %s\r\nTo: %s\r\nDate: %s\r\nSubject: SES relay credential probe\r\n\r\nCredential rotation check.\r\n",
		sender, simulatorRecipient, time.Now().UTC().Format(time.RFC1123Z))
	if _, err := io.WriteString(data, message); err != nil {
		return "", errors.New("could not send the SES probe body")
	}
	accepted, err := data.CloseWithResponse()
	if err != nil {
		return "", errors.New("SES did not confirm probe submission")
	}
	match := sesReply.FindStringSubmatch(accepted.StatusText)
	if match == nil {
		return "", errors.New("SES did not return a usable SMTP acceptance receipt")
	}
	return match[1], nil
}
