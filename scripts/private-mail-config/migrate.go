package main

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

const (
	migrationToolVersion = "stalwart-migrate 1.0.8"
	// The tool's state and report stay beside the new store: its rollback needs them.
	migrationState = ".private-mail-migration"
	// Every setup, and the next migration, refuses a store with this marker.
	storeGenerationUnfinished = "migrating\n"
)

//go:embed migration-answers.toml
var migrationAnswers []byte

// The only losses accepted: settings that 1.x does not have. Anything else that the
// tool reports as lost or changed, above all a person's data, refuses the result.
var migrationLosses = map[string]bool{
	"Account dropped": true, "Role dropped": true, "SpamTag dropped": true, "OidcProvider dropped": true, "DmarcReportSettings dropped": true,
	"TlsReportSettings dropped": true, "SieveSystemInterpreter dropped": true, "SystemSettings dropped": true,
	// The bundled web interface, which the next setup replaces.
	"Application changed": true,
}

type migration struct {
	runtime              bootstrapRuntime
	tool, source, target string
	readOnly             func(string) bool
}

// migrateCommand copies a 0.16.27 store on a read-only volume to a 1.2.1 store on an
// empty one. It reads no credential, and its output names only the failed step.
func migrateCommand(args []string, log io.Writer) int {
	f := flag.NewFlagSet("migrate", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	source := f.String("source", "", "read-only volume of the stopped 0.16.27 server")
	target := f.String("target", "", "new, empty volume")
	if f.Parse(args) != nil || f.NArg() != 0 || !filepath.IsAbs(*source) || !filepath.IsAbs(*target) {
		_, _ = fmt.Fprintln(log, "Email store migration refused invalid arguments.")
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, timeout := context.WithTimeout(ctx, time.Hour)
	defer timeout()
	claimed, err := migrateStore(ctx, migration{
		runtime: bootstrapRuntime{server: "/usr/local/bin/stalwart", cli: "/usr/local/bin/stalwart-cli",
			url: "http://127.0.0.1:" + bootstrapRecoveryPort, startup: 2 * time.Minute, shutdown: 30 * time.Second},
		tool: "/usr/local/bin/stalwart-migrate", source: filepath.Clean(*source), target: filepath.Clean(*target),
		readOnly: func(dir string) bool { return errors.Is(syscall.Access(dir, 2), syscall.EROFS) },
	})
	message, status := migrationResult(claimed, err)
	if _, err := fmt.Fprintln(log, message); err != nil {
		return 3
	}
	return status
}

// migrationResult ends with 2 when nothing was written, so that the same volumes can be
// tried again, and with 3 when the target must be discarded.
func migrationResult(claimed bool, err error) (string, int) {
	if err == nil {
		return "Email store migrated and verified; the new volume is marked as made by 1.x.", 0
	}
	if claimed {
		return fmt.Sprintf("Email store migration failed at its %s; discard the new volume. The old one is unchanged.", err), 3
	}
	return fmt.Sprintf("Email store migration refused at its %s. Both volumes are unchanged.", err), 2
}

// migrateStore reports whether it claimed the target. Before that it writes to neither
// volume. After that only the last step makes the target usable.
func migrateStore(ctx context.Context, m migration) (claimed bool, result error) {
	failed := func(step string) (bool, error) { return claimed, errors.New(step) }
	profile, err := schemaFor("1.2.1")
	if err != nil || verifyRuntimeTools(ctx, m.runtime, profile) != nil || verifyToolVersion(ctx, m.tool, migrationToolVersion) != nil {
		return failed("tool versions")
	}
	if !m.sourceAtRest() {
		return failed("source volume")
	}
	if !emptyVolume(m.target) {
		return failed("target volume")
	}
	work, err := os.MkdirTemp("", "private-mail-migration-")
	if err != nil {
		return failed("workspace")
	}
	defer func() {
		if os.RemoveAll(work) != nil && result == nil {
			result = errors.New("workspace")
		}
	}()
	source, err := storeConfiguration(work, "source", filepath.Join(m.source, "data"))
	if err != nil {
		return failed("workspace")
	}
	// Every question of the tool about this store has an answer here.
	state := filepath.Join(work, "preparation")
	if answer(state, migrationAnswers) != nil || m.run(ctx, work, "prepare", "--non-interactive", "--source", source, "--state", state) != nil {
		return failed("preparation")
	}
	// Both servers could deliver a message that waits in both stores.
	if queued, err := m.queuedMessages(ctx, work, source); err != nil || queued != 0 {
		return failed("outbound queue")
	}

	marker := filepath.Join(m.target, storeGenerationMarker)
	if writeStoreGeneration(marker, storeGenerationUnfinished) != nil {
		return failed("target volume")
	}
	claimed = true
	if syncDirectory(m.target) != nil {
		return failed("claim")
	}
	state = filepath.Join(m.target, migrationState)
	target, err := storeConfiguration(work, "target", filepath.Join(m.target, "data"))
	if err != nil || answer(state, migrationAnswers) != nil {
		return failed("claim")
	}
	if m.run(ctx, work, "run", "--final", "--yes", "--verify-full", "--progress-interval", "0", "--source", source, "--target", target, "--state", state) != nil {
		return failed("copy")
	}
	status, err := m.status(ctx, work, state)
	if err != nil || !status.copied() || !status.verified() {
		return failed("verification")
	}
	if m.unexpectedLoss(ctx, work, state) {
		return failed("report")
	}
	if !m.sourceAtRest() {
		return failed("source volume")
	}
	// The store is on the disk before the marker that makes it usable.
	syscall.Sync()
	next := marker + ".new"
	if writeStoreGeneration(next, storeGenerationV1) != nil || os.Rename(next, marker) != nil || syncDirectory(m.target) != nil {
		return failed("marker")
	}
	return claimed, nil
}

// sourceAtRest requires an unmarked store that cannot be written and that no server
// on this machine holds open. The tool itself watches for changes before it copies.
func (m migration) sourceAtRest() bool {
	data, err := os.Lstat(filepath.Join(m.source, "data"))
	if err != nil || !data.IsDir() || !m.readOnly(m.source) {
		return false
	}
	if _, err = os.Lstat(filepath.Join(m.source, storeGenerationMarker)); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	file, err := os.Open(filepath.Join(m.source, "data", "LOCK"))
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
	return syscall.FcntlFlock(file.Fd(), syscall.F_GETLK, &lock) == nil && lock.Type == syscall.F_UNLCK
}

// emptyVolume accepts only what a new file system holds.
func emptyVolume(dir string) bool {
	entries, err := os.ReadDir(dir)
	for _, entry := range entries {
		if entry.Name() != "lost+found" || !entry.IsDir() {
			return false
		}
	}
	return err == nil
}

func storeConfiguration(work, name, path string) (string, error) {
	file := filepath.Join(work, name+".json")
	content, err := json.Marshal(map[string]any{"@type": "RocksDb", "path": path, "bufferSize": 33554432, "cacheSize": 33554432})
	return file, errors.Join(err, os.WriteFile(file, content, 0600))
}

// answer makes a state directory of the tool that holds its answers.
func answer(state string, answers []byte) error {
	return errors.Join(os.Mkdir(state, 0700), os.WriteFile(filepath.Join(state, "answers.toml"), answers, 0600))
}

func (m migration) command(ctx context.Context, work string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, m.tool, args...)
	command.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + work, "TMPDIR=" + work}
	// What the tool prints names accounts and settings. Its report keeps it.
	command.Stdout, command.Stderr, command.WaitDelay = io.Discard, io.Discard, 5*time.Second
	return command
}

func (m migration) run(ctx context.Context, work string, args ...string) error {
	return m.command(ctx, work, args...).Run()
}

func (m migration) read(ctx context.Context, work string, result any, args ...string) error {
	command := m.command(ctx, work, append(args, "--format", "json")...)
	var output boundedOutput
	command.Stdout = &output
	if err := command.Run(); err != nil {
		return err
	}
	return json.Unmarshal(output.Bytes(), result)
}

// migrationStatus is what the tool recorded about the runs of one state directory.
type migrationStatus struct {
	Runs []struct {
		Mode, Status string
		Stats        map[string]int
	}
}

func (m migration) status(ctx context.Context, work, state string) (migrationStatus, error) {
	var status migrationStatus
	return status, m.read(ctx, work, &status, "status", "--state", state)
}

// stats are those of the only run of a mode, if it succeeded and counted every key.
func (s migrationStatus) stats(mode string, keys ...string) (map[string]int, bool) {
	var found map[string]int
	for _, run := range s.Runs {
		if run.Mode != mode {
			continue
		}
		if found != nil || run.Status != "ok" || run.Stats == nil {
			return nil, false
		}
		found = run.Stats
	}
	for _, key := range keys {
		if _, counted := found[key]; !counted {
			return nil, false
		}
	}
	return found, found != nil
}

// copied says that the final run copied at least one account and lost nothing.
func (s migrationStatus) copied() bool {
	final, ok := s.stats("final", "accounts_full", "accounts_failed", "errors", "objects_skipped")
	return ok && final["accounts_full"] > 0 && final["accounts_failed"] == 0 && final["errors"] == 0 && final["objects_skipped"] == 0
}

// verified says that the tool compared every copied account and found no difference.
func (s migrationStatus) verified() bool {
	final, _ := s.stats("final")
	verify, ok := s.stats("verify", "accounts_checked", "mismatches", "unexplained")
	return ok && verify["accounts_checked"] == final["accounts_full"] && verify["mismatches"] == 0 && verify["unexplained"] == 0
}

func (m migration) unexpectedLoss(ctx context.Context, work, state string) bool {
	var rows []struct {
		Severity, Category, Object string
		Account                    json.RawMessage
	}
	if m.read(ctx, work, &rows, "report", "--state", state) != nil || rows == nil {
		return true
	}
	for _, row := range rows {
		global := len(row.Account) == 0 || string(row.Account) == "null"
		if row.Severity != "info" && (row.Severity != "warning" || !global || !migrationLosses[row.Object+" "+row.Category]) {
			return true
		}
	}
	return false
}

// queuedMessages copies only the queue, into a scratch store, and counts it there with
// the 1.x server. The tool's own count also holds outgoing reports, which may wait.
func (m migration) queuedMessages(ctx context.Context, work, source string) (int, error) {
	state := filepath.Join(work, "queue-state")
	target, err := storeConfiguration(work, "queue", filepath.Join(work, "queue"))
	if err != nil {
		return 0, err
	}
	if err = answer(state, queueAnswers()); err != nil {
		return 0, err
	}
	// It ends with a failed verification, because everything else is left out.
	_ = m.run(ctx, work, "run", "--final", "--yes", "--progress-interval", "0", "--source", source, "--target", target, "--state", state)
	status, err := m.status(ctx, work, state)
	if err != nil || !status.copied() {
		return 0, errConfiguration
	}
	runtime := m.runtime
	runtime.serverArgs = []string{"--config", target}
	management := recoveryManagement(runtime.url, rand.Text())
	stop, err := startRecovery(ctx, runtime, management, work)
	if err != nil {
		return 0, err
	}
	answered, err := management.call(ctx, "QueuedMessage", "query", map[string]any{"limit": 1, "calculateTotal": true})
	if err = errors.Join(err, stop()); err != nil {
		return 0, err
	}
	total, counted := answered["total"].(float64)
	if !counted {
		return 0, errConfiguration
	}
	return int(total), nil
}

// queueAnswers are the migration's answers, but only the queue is copied.
func queueAnswers() []byte {
	lines := bytes.Split(migrationAnswers, []byte("\n"))
	for i, line := range lines {
		if bytes.HasPrefix(line, []byte("include = ")) {
			lines[i] = []byte(`include = ["queue"]`)
		}
	}
	return bytes.Join(lines, []byte("\n"))
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
