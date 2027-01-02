package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
)

// smtpPassword follows the conversion in
// https://docs.aws.amazon.com/ses/latest/dg/smtp-credentials.html.
func smtpPassword(secret, region string) string {
	key := []byte("AWS4" + secret)
	for _, value := range []string{"11111111", region, "ses", "aws4_request", "SendRawEmail"} {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(value))
		key = mac.Sum(nil)
	}
	return base64.StdEncoding.EncodeToString(append([]byte{0x04}, key...))
}
