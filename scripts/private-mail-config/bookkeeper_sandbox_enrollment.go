package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const bookkeeperEnrollmentFile = "bookkeeper-sandbox-mail.json"
const bookkeeperCredentialDescription = "Managed Bookkeeper sandbox connection"
const bookkeeperVerifiedReceiptMode = 0640

type bookkeeperEnrollmentRun struct {
	dir             string
	staged          bool
	fixture         bool
	fixtureVerified bool
}

type bookkeeperEnrollmentReceipt struct {
	Origin       string `json:"origin"`
	AccountID    string `json:"accountId"`
	Username     string `json:"username"`
	Description  string `json:"description"`
	CredentialID string `json:"credentialId,omitempty"`
	Password     string `json:"password,omitempty"`
	Verified     bool   `json:"verified"`
}

// enrollBookkeeperSandbox runs under the mail-store lock with the loopback
// recovery administrator. Only a verified receipt can be sent to custody.
func (m management) enrollBookkeeperSandbox(ctx context.Context, dir, host, domain, account string) error {
	if !filepath.IsAbs(dir) || !hostnameUnder(host, domain) || len(domain) > 200 || !jmapIDPattern.MatchString(account) {
		return errConfiguration
	}
	dir = filepath.Clean(dir)
	// The stated parent already exists on the mail volume. Make the private
	// leaf durable before issuing a password that Stalwart only returns once.
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return errConfiguration
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errConfiguration
	}
	if err := syncDirectory(filepath.Dir(dir)); err != nil {
		return errConfiguration
	}

	binding := bookkeeperEnrollmentReceipt{
		Origin: "https://" + host, AccountID: account, Username: bookkeeperSandboxName + "@" + domain,
	}
	receipt, published, err := readBookkeeperEnrollment(dir, binding)
	if err != nil {
		return err
	}
	credentials, err := m.managedAppPasswords(ctx, account)
	if err != nil {
		return err
	}

	path := filepath.Join(dir, bookkeeperEnrollmentFile)
	if receipt.CredentialID == "" {
		// If issuance succeeded but the one-time response was lost, preserve
		// that credential and refuse a second issuance.
		if len(credentials) != 0 {
			return errConfiguration
		}
		if receipt.Description == "" {
			receipt.Description = bookkeeperCredentialDescription + " " + rand.Text()
			if err := writePrivateEnrollment(path, receipt, false, 0600); err != nil {
				return err
			}
		}
		id, secret, err := m.createManagedAppPassword(ctx, account, "bookkeeper", receipt.Description)
		if err != nil {
			return err
		}
		receipt.CredentialID, receipt.Password = id, secret
		if err := writePrivateEnrollment(path, receipt, true, 0600); err != nil {
			return err
		}
		credentials, err = m.managedAppPasswords(ctx, account)
		if err != nil {
			return err
		}
	}
	if len(credentials) != 1 {
		return errConfiguration
	}
	record, _ := credentials[0].(map[string]any)
	if record["id"] != receipt.CredentialID || record["description"] != receipt.Description || record["secret"] != nil {
		return errConfiguration
	}
	if published {
		return nil
	}
	receipt.Verified = true
	// Keep the directory owner-only. The publisher mounts this exact file read-only
	// and uses the mail group to read the verified handoff.
	return writePrivateEnrollment(path, receipt, true, bookkeeperVerifiedReceiptMode)
}

func readBookkeeperEnrollment(dir string, binding bookkeeperEnrollmentReceipt) (bookkeeperEnrollmentReceipt, bool, error) {
	info, err := os.Lstat(filepath.Join(dir, bookkeeperEnrollmentFile))
	if os.IsNotExist(err) {
		return binding, false, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return bookkeeperEnrollmentReceipt{}, false, errConfiguration
	}
	mode := info.Mode().Perm()
	published := mode == bookkeeperVerifiedReceiptMode
	if mode != 0600 && !published {
		return bookkeeperEnrollmentReceipt{}, false, errConfiguration
	}
	raw, err := privateInput(dir, bookkeeperEnrollmentFile, 4096)
	var receipt bookkeeperEnrollmentReceipt
	if err != nil || json.Unmarshal(raw, &receipt) != nil {
		return bookkeeperEnrollmentReceipt{}, false, errConfiguration
	}
	token, matches := strings.CutPrefix(receipt.Description, bookkeeperCredentialDescription+" ")
	if !matches || !enrollmentAttemptToken.MatchString(token) || receipt.Origin != binding.Origin ||
		receipt.AccountID != binding.AccountID || receipt.Username != binding.Username ||
		published && !receipt.Verified ||
		receipt.CredentialID == "" && (receipt.Password != "" || receipt.Verified) ||
		receipt.CredentialID != "" && (!jmapIDPattern.MatchString(receipt.CredentialID) || !managedAppPassword.MatchString(receipt.Password)) {
		return bookkeeperEnrollmentReceipt{}, false, errConfiguration
	}
	return receipt, published, nil
}
