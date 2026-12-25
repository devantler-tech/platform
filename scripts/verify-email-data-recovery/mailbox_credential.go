package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The workflow hands over the mailbox sign-in as a file in runner memory, like the
// cluster credential, so that no child process finds it in its environment.
const mailboxPasswordFile = "EMAIL_RECOVERY_APP_PASSWORD_FILE"

var mailboxPasswordPattern = regexp.MustCompile(`^[!-~]{16,512}$`)

// mailboxPassword reads the app password the maintainer makes for one proof and
// deletes afterwards. The account has two-factor sign-in, so its own password is
// not accepted. An app password is stored with the account, so it also opens the
// restored copy. Its value never enters an error.
func mailboxPassword(env func(string) string) (string, error) {
	refused := errors.New("mailbox-credential")
	path := env(mailboxPasswordFile)
	if !filepath.IsAbs(path) {
		return "", refused
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 1024 {
		return "", refused
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- the workflow names its own private file.
	if err != nil {
		return "", refused
	}
	password := strings.TrimRight(string(raw), "\r\n")
	if !mailboxPasswordPattern.MatchString(password) {
		return "", refused
	}
	return password, nil
}
