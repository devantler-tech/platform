package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func installOnHost(ctx context.Context, in io.Reader, out io.Writer) int {
	refuse := func(stage string) int {
		_, _ = fmt.Fprintf(out, "AGENT_MAIL_INSTALL=UNVERIFIED stage=%s\n", stage)
		return 2
	}
	result, err := exec.CommandContext(ctx, "/usr/bin/security", "default-keychain", "-d", "user").Output()
	if err != nil {
		return refuse("default-keychain")
	}
	path, err := strconv.Unquote(strings.TrimSpace(string(result)))
	if err != nil || !filepath.IsAbs(path) || strings.ContainsAny(path, "\"\\\x00\r\n") {
		return refuse("default-keychain")
	}

	// Serialize host installs without touching the Keychain database or adding
	// a persistent lock file. The lock is released if this process exits.
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return refuse("install-lock")
	}
	defer func() { _ = directory.Close() }()
	if syscall.Flock(int(directory.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return refuse("install-lock")
	}

	store := agentPasswordStore{
		read: func(ctx context.Context) (credential, error) { return readKeychainCredential(ctx, path) },
		update: func(ctx context.Context, password string) error {
			// Feed the trusted Keychain tool over stdin so the app password does
			// not appear in argv, the environment or the command's output.
			command := exec.CommandContext(ctx, "/usr/bin/security", "-q", "-i")
			command.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -a %s -s %s -w %s \"%s\"\n",
				agentMailbox, keychainService, password, path))
			return command.Run()
		},
	}
	return installAgentPassword(ctx, in, out, store, func(candidate credential) bool {
		return run(ctx, submissionServer, candidate, false, io.Discard) == 0
	})
}
