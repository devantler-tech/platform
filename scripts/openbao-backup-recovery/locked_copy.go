package main

import (
	"path/filepath"
	"regexp"
)

type recoveryCredentials struct{ Root, Unseal string }

var (
	lockedRootToken = regexp.MustCompile(`^[A-Za-z0-9._-]{20,256}$`)
	lockedUnsealKey = regexp.MustCompile(`^[A-Za-z0-9+/=]{32,256}$`)
)

// lockedCopyCredentials admits the root token and unseal key the workflow
// opened from their locked copy (scripts/open-openbao-unseal-copy.sh) into
// the private handoff. Each must be a private file of this user holding only
// its well-formed value, with nothing around it.
func lockedCopyCredentials(dir string) (recoveryCredentials, error) {
	refuse := func() (recoveryCredentials, error) { return recoveryCredentials{}, errEvidence }
	root, err := privateInput(filepath.Join(dir, "root-token"), 512)
	if err != nil {
		return refuse()
	}
	defer clear(root)
	key, err := privateInput(filepath.Join(dir, "unseal-key"), 512)
	if err != nil {
		return refuse()
	}
	defer clear(key)
	if !lockedRootToken.Match(root) || !lockedUnsealKey.Match(key) {
		return refuse()
	}
	return recoveryCredentials{Root: string(root), Unseal: string(key)}, nil
}
