package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--resolve-binding" {
		binding, err := resolveRoleStore(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"), os.Getenv("LANE_MEMORY_STORE_BINDINGS"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "lane-state:", err)
			os.Exit(1)
		}
		fmt.Println(resolvedBinding(binding))
		return
	}
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "lane-state: expected a state origin and a harness command")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1], os.Args[2:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "lane-state:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, address string, args []string, stdin io.Reader, stdout, stderr io.Writer) (err error) {
	runTurn := runClaude
	var canary *apiCanary
	codex, signInOrigin := false, ""
	if len(args) > 0 {
		switch args[0] {
		case "--codex-stdio":
			runTurn, args, codex = runCodex, args[1:], true
			if len(args) > 0 && args[0] == "--sign-in" {
				if len(args) < 2 || args[1] == "" {
					return errors.New("--sign-in requires the sign-in store's origin")
				}
				signInOrigin, args = args[1], args[2:]
			}
		case "--claude-api-canary":
			now := time.Now()
			canary, err = newAPICanary(os.Getenv("LANE_CLAUDE_API_CANARY_STARTS"), now)
			if err != nil {
				return err
			}
			deadline, err := canary.invocationDeadline(os.Getenv("KAGENT_SCHEDULED_INVOCATION"), os.Getenv("LANE_CLAUDE_API_CANARY_SCHEDULE_ID"), now)
			if err != nil {
				return err
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
			args = args[1:]
		}
	}
	if len(args) == 0 {
		return errors.New("missing harness command")
	}
	store, err := newStore(address)
	if err != nil {
		return err
	}
	defer store.client.CloseIdleConnections()

	// A run takes its provider's sign-in before its role's memory, so no two
	// runs each hold one and wait for the other.
	var signIn *signInSession
	if signInOrigin != "" {
		if signIn, err = openSignIn(ctx, signInOrigin, stderr); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, signIn.close(ctx)) }()
	} else if codex {
		if err := removeFile(codexRequirements); err != nil {
			return fmt.Errorf("remove the sign-in requirements: %w", err)
		}
	}

	lease, err := store.acquire(ctx, stderr)
	if err != nil {
		return fmt.Errorf("take state lease: %w", err)
	}
	unlock := func() error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := lease.unlock(cleanup); err != nil {
			return fmt.Errorf("release state lease: %w", err)
		}
		return nil
	}
	release := true
	defer func() {
		if release {
			if unlockErr := unlock(); unlockErr != nil {
				err = errors.Join(err, unlockErr)
			}
		}
	}()

	scratch, err := os.MkdirTemp("", "lane-memory.")
	if err != nil {
		return err
	}
	defer func() {
		if cleanupErr := os.RemoveAll(scratch); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove restored state: %w", cleanupErr))
		}
	}()
	workspace := filepath.Join(scratch, "memory")
	if err := os.Mkdir(workspace, 0700); err != nil {
		return err
	}
	if err := store.restore(ctx, workspace); err != nil {
		return fmt.Errorf("restore state: %w", err)
	}
	if canary != nil {
		if err := canary.admit(ctx, lease, workspace); err != nil {
			return fmt.Errorf("admit Claude API canary: %w", err)
		}
	}
	archive := filepath.Join(scratch, "state.tar")
	original, err := writeArchive(workspace, archive)
	if err != nil {
		return fmt.Errorf("read restored state: %w", err)
	}

	processCtx, cancelProcess := context.WithCancel(ctx)
	defer cancelProcess()
	keepCtx, stopKeeping := context.WithCancel(ctx)
	keep := func(lease *stateLease) <-chan error {
		result := make(chan error, 1)
		if lease == nil {
			result <- nil
			return result
		}
		go func() {
			err := keepLease(keepCtx, lease)
			result <- err
			if err != nil {
				cancelProcess()
			}
		}()
		return result
	}
	leaseResult := keep(lease)
	var signInLease *stateLease
	if signIn != nil {
		signInLease = signIn.lease
	}
	signInResult := keep(signInLease)
	terminal, success, processErr := runTurn(processCtx, args, stdin, stdout, stderr, workspace)
	stopKeeping()
	memoryKept, signInKept := <-leaseResult, <-signInResult
	if signInKept != nil {
		signInKept = fmt.Errorf("keep sign-in lease: %w", signInKept)
	}
	if memoryKept != nil {
		release = false
		return errors.Join(fmt.Errorf("keep state lease: %w", memoryKept), signInKept)
	}
	if signInKept != nil {
		return signInKept
	}
	if !success {
		// The driver stops the process within seconds of a turn's last frame,
		// so the sign-in Codex may have refreshed is saved before it is passed on.
		closed := signIn.close(ctx)
		if len(terminal) != 0 {
			_, writeErr := stdout.Write(terminal)
			return errors.Join(processErr, closed, writeErr)
		}
		return errors.Join(processErr, closed)
	}
	if processErr != nil {
		return processErr
	}
	if canary != nil {
		if err := checkAPICanaryReply(terminal); err != nil {
			return err
		}
		if err := canary.saveReceipt(workspace); err != nil {
			return fmt.Errorf("write Claude API canary receipt: %w", err)
		}
	}

	updated, err := writeArchive(workspace, archive)
	if err != nil {
		return fmt.Errorf("archive state: %w", err)
	}
	if original != updated {
		// Once this refresh may have taken effect, an interrupted save leaves
		// an endless lease. Release it only after the whole archive is saved.
		release = false
		if _, err := lease.refresh(ctx, "Infinite"); err != nil {
			return fmt.Errorf("fence state save: %w", err)
		}
		if err := lease.save(ctx, archive); err != nil {
			return fmt.Errorf("save state: %w", err)
		}
	}

	release = false
	if err := unlock(); err != nil {
		return err
	}
	// A run reports success only once the sign-in it refreshed is saved.
	if err := signIn.close(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = stdout.Write(terminal)
	return err
}

func keepLease(ctx context.Context, lease *stateLease) error {
	renew := time.NewTicker(2 * time.Hour)
	defer renew.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-renew.C:
			if _, err := lease.refresh(ctx, leaseTime); err != nil {
				// The owning turn's cleanup cancels this tick as it ends.
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
	}
}

func runClaude(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, workspace string) ([]byte, bool, error) {
	command := exec.CommandContext(ctx, args[0], args[1:]...)
	command.WaitDelay = time.Second
	// Give Claude Code's tools access to this turn's workspace. The restored files
	// are role data, so Claude must not load instruction files from this path: no
	// CLAUDE.md, and the archive never holds a .claude (checkStateEntry).
	command.Args = append(command.Args, "--add-dir", workspace)
	// Admission has already consumed this proof. The model process has no use
	// for it, including when another Claude role shares this executable.
	environment := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "KAGENT_SCHEDULED_INVOCATION=")
	})
	command.Env = append(environment,
		"LANE_MEMORY_DIR="+workspace,
		"CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD=0",
	)
	command.Stdin = stdin
	// Let os/exec own both output pipes so WaitDelay covers inherited
	// descriptors after an ordinary exit as well as after cancellation.
	stream, writer := io.Pipe()
	defer func() { _ = stream.Close() }()
	command.Stdout = writer
	command.Stderr = io.MultiWriter(stderr)
	if err := command.Start(); err != nil {
		_ = writer.Close()
		return nil, false, err
	}
	waited := make(chan error, 1)
	go func() {
		err := command.Wait()
		_ = writer.Close()
		waited <- err
	}()
	terminal, success, readErr := readTurn(stream, stdout)
	if readErr != nil {
		// Unblock the copier when the parser stopped before the child.
		_ = stream.Close()
		_ = command.Process.Kill()
	}
	waitErr := <-waited
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return terminal, success, errors.Join(readErr, waitErr)
}

func readTurn(stream io.Reader, stdout io.Writer) ([]byte, bool, error) {
	var terminal []byte
	var success bool
	lines := bufio.NewScanner(stream)
	lines.Buffer(make([]byte, 0, 64<<10), 64<<20)
	for lines.Scan() {
		line := lines.Bytes()
		var result struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			IsError bool   `json:"is_error"`
			Origin  struct {
				Kind string `json:"kind"`
			} `json:"origin"`
		}
		if json.Unmarshal(line, &result) == nil && result.Type == "result" && result.Origin.Kind != "task-notification" {
			if terminal != nil {
				return nil, false, errors.New("more than one terminal Claude result")
			}
			terminal = append([]byte(nil), line...)
			terminal = append(terminal, '\n')
			success = result.Subtype == "success" && !result.IsError
			continue
		}
		if _, err := stdout.Write(append(line, '\n')); err != nil {
			return nil, false, err
		}
	}
	if err := lines.Err(); err != nil {
		return nil, false, err
	}
	if terminal == nil {
		return nil, false, errors.New("no terminal Claude result before process exit")
	}
	return terminal, success, nil
}
