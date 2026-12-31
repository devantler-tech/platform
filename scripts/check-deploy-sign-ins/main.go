// Command check-deploy-sign-ins warns before the deploy certificates or the
// Claude lane's sign-in expire. Its public output contains verdicts and the
// number of days left for the Claude sign-in.
package main

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

const margin = 60 * 24 * time.Hour
const claudeSignInDirectory = "k8s/providers/hetzner/infrastructure/agents/claude-subscription"

var errUnreadable = errors.New("unreadable")

// kubeCertificates returns the certificates of the admin@prod context, which is
// the one deploys use.
func kubeCertificates(raw []byte) ([]string, error) {
	var config struct {
		Contexts []struct {
			Name    string
			Context struct{ Cluster, User string }
		}
		Clusters []struct {
			Name    string
			Cluster struct {
				CA string `json:"certificate-authority-data"`
			}
		}
		Users []struct {
			Name string
			User struct {
				Certificate string `json:"client-certificate-data"`
			}
		}
	}
	if yaml.Unmarshal(raw, &config) != nil {
		return nil, errUnreadable
	}

	for _, context := range config.Contexts {
		if context.Name != "admin@prod" {
			continue
		}

		var ca, certificate string

		for _, cluster := range config.Clusters {
			if cluster.Name == context.Context.Cluster {
				ca = cluster.Cluster.CA
			}
		}

		for _, user := range config.Users {
			if user.Name == context.Context.User {
				certificate = user.User.Certificate
			}
		}

		return []string{ca, certificate}, nil
	}

	return nil, errUnreadable
}

// talosCertificates returns the certificates of the current context.
func talosCertificates(raw []byte) ([]string, error) {
	var config struct {
		Context  string
		Contexts map[string]struct{ CA, Crt string }
	}
	if yaml.Unmarshal(raw, &config) != nil {
		return nil, errUnreadable
	}

	current, ok := config.Contexts[config.Context]
	if !ok {
		return nil, errUnreadable
	}

	return []string{current.CA, current.Crt}, nil
}

// earliest returns the first end date among base64-encoded PEM certificates.
func earliest(encoded []string) (time.Time, error) {
	var first time.Time

	for _, value := range encoded {
		text, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return time.Time{}, errUnreadable
		}

		parsed := 0

		for block, tail := pem.Decode(text); block != nil; block, tail = pem.Decode(tail) {
			certificate, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return time.Time{}, errUnreadable
			}

			if first.IsZero() || certificate.NotAfter.Before(first) {
				first = certificate.NotAfter
			}

			parsed++
		}

		// pem.Decode skips a damaged block without an error, so count them.
		if parsed == 0 || parsed != bytes.Count(text, []byte("-----BEGIN")) {
			return time.Time{}, errUnreadable
		}
	}

	return first, nil
}

// check returns 0 when every certificate lasts longer than the margin. One that
// cannot be read never counts as fine.
func check(now time.Time, kube, talos string, out io.Writer) int {
	status := 0

	for _, config := range []struct {
		name, value  string
		certificates func([]byte) ([]string, error)
	}{
		{"KUBE_CONFIG", kube, kubeCertificates},
		{"TALOS_CONFIG", talos, talosCertificates},
	} {
		verdict := "OK, more than 60 days left"

		encoded, err := config.certificates([]byte(config.value))

		var end time.Time
		if err == nil {
			end, err = earliest(encoded)
		}

		switch {
		case err != nil:
			status, verdict = 1, "UNKNOWN, its certificates cannot be read"
		case end.Before(now.Add(margin)):
			status, verdict = 1, "RENEW NOW, a certificate has less than 60 days left; see docs/renew-deploy-sign-ins.md"
		}

		_, _ = fmt.Fprintf(out, "%s: %s\n", config.name, verdict)
	}

	return status
}

// checkClaudeSignIn uses the recorded issuance date and a UTC calendar year.
func checkClaudeSignIn(now time.Time, path string, out io.Writer) int {
	issueDate, readErr := os.ReadFile(path)
	issued, parseErr := time.Parse(time.DateOnly, strings.TrimSpace(string(issueDate)))
	today := now.UTC().Truncate(24 * time.Hour)
	if readErr != nil || parseErr != nil || issued.After(today) {
		_, _ = fmt.Fprintln(out, "Claude sign-in: UNKNOWN, its issue date is missing or invalid; see "+claudeSignInDirectory+"/README.md")

		return 1
	}

	left := issued.AddDate(1, 0, 0).Sub(today)
	days := int(left / (24 * time.Hour))
	switch {
	case left <= 0:
		_, _ = fmt.Fprintln(out, "Claude sign-in: RENEW NOW, sign-in expired; the maintainer must replace it; see "+claudeSignInDirectory+"/README.md")
	case left <= margin:
		_, _ = fmt.Fprintf(out, "Claude sign-in: RENEW NOW, %d days left; the maintainer must replace it; see %s/README.md\n",
			days, claudeSignInDirectory)
	default:
		_, _ = fmt.Fprintf(out, "Claude sign-in: OK, %d days left\n", days)

		return 0
	}

	return 1
}

func main() {
	now := time.Now()
	deployStatus := check(now, os.Getenv("KUBE_CONFIG"), os.Getenv("TALOS_CONFIG"), os.Stdout)
	claudeStatus := checkClaudeSignIn(now, claudeSignInDirectory+"/sign-in-issued-on.txt", os.Stdout)
	os.Exit(max(deployStatus, claudeStatus))
}
