package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRestoredMailboxRequiresAnExistingMessageBody(t *testing.T) {
	for _, test := range []struct {
		name, body, endpoint, credential, verdict string
	}{
		{"matching bytes", "synthetic message", "", "", "RECOVERY_MAIL=MAILBOX_READ"},
		{"truncated bytes", "synthetic", "", "", "RECOVERY_MAIL=REFUSED stage=message"},
		{"empty bytes", "", "", "", "RECOVERY_MAIL=REFUSED stage=message"},
		{"remote listener", "", "http://example.test:8080", "", "RECOVERY_MAIL=REFUSED stage=endpoint"},
		{"invalid credential", "", "", "refused-secret", "RECOVERY_MAIL=REFUSED stage=credential"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRehearsal(t)
			f.mail.mails = f.mail.mails[:1]
			f.mail.mails[0]["size"] = float64(len("synthetic message"))
			f.mail.contents["blob0"] = test.body
			endpoint := test.endpoint
			if endpoint == "" {
				endpoint = f.mail.url
			}
			credential := test.credential
			if credential == "" {
				credential = strings.Repeat("a", 64)
			}
			var output bytes.Buffer
			status := readRestoredMailbox(t.Context(), endpoint, strings.NewReader(credential), &output)
			if output.String() != test.verdict+"\n" || (status == 0) != (test.verdict == "RECOVERY_MAIL=MAILBOX_READ") {
				t.Fatal("wrong readback verdict")
			}
		})
	}
}
