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
	if len(os.Args) == 2 && os.Args[1] == "--stop-hook" {
		// Exit code 2 would send the run back too, so a failure is only told.
		if err := askStop(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "lane-state: the stop hook could not ask:", err)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--helper-guard" {
		// Codex refuses the call only on exit code 2, and lets it through on any other failure.
		if err := guardHelper(os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, "lane-helper-guard:", err)
			os.Exit(2)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--resolve-effort" {
		effort, err := agentEffort(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"), os.Getenv(effortsVariable))
		if err != nil {
			fmt.Fprintln(os.Stderr, "lane-state:", err)
			os.Exit(1)
		}
		fmt.Println(effort)
		return
	}
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "lane-state: expected a state origin and a harness command")
		os.Exit(2)
	}
	// The image's runs leave their records in their role's store (record.go).
	recordRuns = true
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	start, args := run, os.Args[1:]
	if args[0] == "--without-role" {
		start, args = runWithoutRole, args[1:]
	}
	if err := start(ctx, args[0], args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "lane-state:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, address string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	store, err := newStore(address)
	if err != nil {
		return err
	}
	defer store.client.CloseIdleConnections()
	record := &runRecord{}
	before := folderNames()
	terminal, err := runWithState(ctx, store, args, stdin, stdout, stderr, record)
	// The record is saved once the run has saved its memory, released its lease
	// and saved its sign-in (record.go).
	recordErr := saveRunRecord(ctx, store, record, err, stderr)
	// The agent service copies what is left once the last frame is out, and stops the
	// process, so the clean-up comes before it. A run that is being stopped has no time.
	if ctx.Err() == nil {
		clearLeftovers(before, stderr)
	}
	if err == nil && recordErr != nil {
		// A run reports success only once its record is saved.
		return recordErr
	}
	if len(terminal) != 0 {
		_, writeErr := stdout.Write(terminal)
		err = errors.Join(err, writeErr)
	}
	return errors.Join(err, recordErr)
}

// runWithoutRole runs one Codex turn of an Agent without a role. It holds the
// provider's sign-in as every run of that provider does, and knows no role
// store: it restores no memory, tells the run of none, and saves no record.
func runWithoutRole(ctx context.Context, signInOrigin string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("missing harness command")
	}
	processCtx, cancelProcess := context.WithCancel(ctx)
	defer cancelProcess()
	signIn, err := openSignIn(ctx, signInOrigin, stderr)
	if err != nil {
		return err
	}
	signIn.keep(ctx, cancelProcess)
	terminal, success, err := runCodex(processCtx, args, stdin, stdout, stderr, "", &runRecord{})
	// The driver stops the process within seconds of a turn's last frame, so the
	// sign-in is saved first. A run reports success only once that is done.
	err = errors.Join(err, signIn.close(ctx))
	if len(terminal) != 0 && (!success || err == nil) {
		_, writeErr := stdout.Write(terminal)
		err = errors.Join(err, writeErr)
	}
	return err
}

// runWithState runs one turn between restoring and saving its role's memory.
// It returns the turn's last frame for run to pass on: on success, or with
// the error of a turn that failed.
func runWithState(ctx context.Context, store *stateStore, args []string, stdin io.Reader, stdout, stderr io.Writer, record *runRecord) ([]byte, error) {
	var retain func(string) error
	switch os.Getenv("LANE_MEMORY_SAVE_MODE") {
	case "":
	case "snapshot":
		retain = func(archive string) error {
			recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTime)
			defer cancel()
			return store.retainPrivateArchive(recovery, archive, stderr)
		}
	default:
		return nil, errors.New("invalid role memory save mode")
	}
	return runWithArchiveMode(ctx, store, args, stdin, stdout, stderr, record, retain)
}

func runWithArchiveMode(ctx context.Context, store *stateStore, args []string, stdin io.Reader, stdout, stderr io.Writer, record *runRecord, retain func(string) error) (_ []byte, err error) {
	runTurn := runClaude
	codex, session, signInOrigin := false, false, ""
	if len(args) > 0 {
		switch args[0] {
		case "--session":
			runTurn, args, session = runSession, args[1:], true
		case "--codex-stdio":
			runTurn, args, codex = runCodex, args[1:], true
			if len(args) > 0 && args[0] == "--sign-in" {
				if len(args) < 2 || args[1] == "" {
					return nil, errors.New("--sign-in requires the sign-in store's origin")
				}
				signInOrigin, args = args[1], args[2:]
			}
		}
	}
	switch {
	case session && len(args) != 0:
		return nil, errors.New("a session runs no harness command")
	case !session && len(args) == 0:
		return nil, errors.New("missing harness command")
	}

	processCtx, cancelProcess := context.WithCancel(ctx)
	defer cancelProcess()

	// A run takes its provider's sign-in before its role's memory, so no two
	// runs each hold one and wait for the other. It keeps the sign-in from then
	// on: losing it stops the wait for memory or the process.
	var signIn *signInSession
	if signInOrigin != "" {
		if signIn, err = openSignIn(ctx, signInOrigin, stderr); err != nil {
			return nil, err
		}
		record.Facts = append(record.Facts, signIn.fact)
		signIn.keep(ctx, cancelProcess)
		defer func() { err = errors.Join(err, signIn.close(ctx)) }()
	} else if codex {
		if err := removeFile(codexRequirements); err != nil {
			return nil, fmt.Errorf("remove the sign-in requirements: %w", err)
		}
	}
	if !session && checkPace(processCtx, codex, args, record) {
		record.started = time.Now().UTC()
		terminal, err := endAhead(codex, stdin, stdout, record)
		record.ended = time.Now().UTC()
		// A run reports success only once the sign-in it refreshed is saved.
		if err := errors.Join(err, signIn.close(ctx)); err != nil {
			return nil, err
		}
		return terminal, nil
	}
	if retain != nil {
		return store.runWithSnapshot(ctx, processCtx, runTurn, args, stdin, stdout, stderr, record, signIn, retain)
	}

	lease, err := store.acquire(processCtx, stderr)
	if err != nil {
		return nil, fmt.Errorf("take state lease: %w", err)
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
		return nil, err
	}
	defer func() {
		if cleanupErr := os.RemoveAll(scratch); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove restored state: %w", cleanupErr))
		}
	}()
	workspace := filepath.Join(scratch, "memory")
	if err := os.Mkdir(workspace, 0700); err != nil {
		return nil, err
	}
	if err := store.restore(ctx, workspace); err != nil {
		return nil, fmt.Errorf("restore state: %w", err)
	}
	archive := filepath.Join(scratch, "state.tar")
	original, err := writeArchive(workspace, archive)
	if err != nil {
		return nil, fmt.Errorf("read restored state: %w", err)
	}
	copies := &checkpoint{lease: lease, base: original}
	current := original
	if resumed, err := copies.resume(ctx, workspace, stderr); err != nil {
		return nil, fmt.Errorf("restore the unfinished run's state: %w", err)
	} else if resumed {
		record.Facts = append(record.Facts, "Memory: goes on from the notes of a run that did not finish")
		if current, err = writeArchive(workspace, archive); err != nil {
			return nil, fmt.Errorf("read the unfinished run's state: %w", err)
		}
	}
	// The record leaves out the private findings the run began and ended with.
	restoredPrivate := privateLines(workspace)

	keepCtx, stopKeeping := context.WithCancel(ctx)
	leaseResult := make(chan error, 1)
	go func() {
		err := keepLease(keepCtx, lease)
		leaseResult <- err
		if err != nil {
			cancelProcess()
		}
	}()
	record.started = time.Now().UTC()
	unfinished := runRecord{Harness: harnessClaude, Facts: slices.Clone(record.Facts), started: record.started}
	switch {
	case codex:
		unfinished.Harness = harnessCodex
	case session:
		unfinished.Harness = harnessNative
	}
	kept := make(chan mostUse, 1)
	go func() { kept <- copies.keep(keepCtx, workspace, current, unfinished, stderr) }()
	terminal, success, processErr := runTurn(processCtx, args, stdin, stdout, stderr, workspace, record)
	record.ended = time.Now().UTC()
	record.turnFailed = !success
	stopKeeping()
	most := <-kept
	most.lookAtFiles()
	record.Facts = append(record.Facts, most.facts()...)
	leaseErr := <-leaseResult
	record.private = append(restoredPrivate, privateLines(workspace)...)
	record.secrets = append(signIn.secrets(), os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"))
	if leaseErr != nil {
		record.leaseLost = true
		release = false
		return nil, fmt.Errorf("keep state lease: %w", leaseErr)
	}
	if !success {
		// The driver stops the process within seconds of a turn's last frame,
		// so the sign-in Codex may have refreshed is saved before it is passed on.
		closed := signIn.close(ctx)
		return terminal, errors.Join(processErr, closed)
	}
	if processErr != nil {
		return nil, processErr
	}

	updated, err := writeArchive(workspace, archive)
	if err != nil {
		return nil, fmt.Errorf("archive state: %w", err)
	}
	if original != updated {
		// Once this refresh may have taken effect, an interrupted save leaves
		// an endless lease. Release it only after the whole archive is saved.
		release = false
		if _, err := lease.refresh(ctx, "Infinite"); err != nil {
			return nil, fmt.Errorf("fence state save: %w", err)
		}
		if err := lease.save(ctx, archive); err != nil {
			return nil, fmt.Errorf("save state: %w", err)
		}
	}
	if err := copies.void(ctx); err != nil {
		if original == updated {
			// The copy still fits this memory, so the next run would take notes this one
			// gave up. Newer memory makes the copy void by itself.
			return nil, fmt.Errorf("void the copy of the run's state: %w", err)
		}
		_, _ = fmt.Fprintf(stderr, "lane-state: the copy of this run's state was not voided: %v\n", err)
	}

	release = false
	if err := unlock(); err != nil {
		return nil, err
	}
	// A run reports success only once the sign-in it refreshed is saved.
	if err := signIn.close(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return terminal, nil
}

func keepLease(ctx context.Context, lease *stateLease) error {
	held := time.Now()
	renew := time.NewTicker(leaseRenewal)
	defer renew.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-renew.C:
			asked := time.Now()
			if _, err := lease.refresh(ctx, leaseTime); err != nil {
				// The owning turn's cleanup cancels this tick as it ends.
				if ctx.Err() != nil {
					return nil
				}
				// A store that does not answer may be back at the next renewal. The run
				// ends before the lease can lapse, and at once if the store says it is gone.
				if errors.Is(err, errLeaseGone) || time.Since(held)+2*leaseRenewal > leaseLasts {
					return err
				}
				continue
			}
			held = asked
		}
	}
}

func runClaude(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, workspace string, record *runRecord) ([]byte, bool, error) {
	record.Harness = harnessClaude
	command := exec.CommandContext(ctx, args[0], args[1:]...)
	command.WaitDelay = time.Second
	// Give Claude Code's tools access to this turn's workspace. The restored files
	// are role data, so Claude must not load instruction files from this path: no
	// CLAUDE.md, and the archive never holds a .claude (checkStateEntry).
	command.Args = append(command.Args, "--add-dir", workspace)
	// The model process has no use for the scheduler's invocation proof,
	// including when another Claude role shares this executable.
	environment := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "KAGENT_SCHEDULED_INVOCATION=")
	})
	command.Env = append(environment,
		"LANE_MEMORY_DIR="+workspace,
		"CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD=0",
	)
	command.Env = append(command.Env, scratchFolder()...)
	command.Stdin = stdin
	back, closeBack := openSendBack(ctx, record)
	defer closeBack()
	command.Env = append(command.Env, back.environment()...)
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
	terminal, success, readErr := readTurn(stream, stdout, record, back)
	claudeFacts(record, terminal)
	claudeUsage(record, terminal, slices.Contains(args, "--resume"))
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

func readTurn(stream io.Reader, stdout io.Writer, record *runRecord, back *sendBack) ([]byte, bool, error) {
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
			Session string `json:"session_id"`
			// Limits is what Claude Code says about the plan's limits in a rate_limit_event.
			Limits json.RawMessage `json:"rate_limit_info"`
			Origin struct {
				Kind string `json:"kind"`
			} `json:"origin"`
		}
		parsed := json.Unmarshal(line, &result) == nil
		// Every frame names the session; the first that does names it for the record.
		if parsed && record.Session == "" {
			back.guard(func() { record.Session = result.Session })
		}
		if parsed && result.Type == "rate_limit_event" {
			back.guard(func() { record.limits.readClaude(result.Limits) })
		}
		back.sawClaude(line)
		if parsed && result.Type == "result" && result.Origin.Kind != "task-notification" {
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
