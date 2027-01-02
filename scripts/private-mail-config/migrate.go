package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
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

// Every loss that is accepted, as the tool reports it without the object's number: the
// settings that 1.x does not have, as a store of 0.16.27 with the declared policy holds
// them. A whole object is lost only where the line says so, and no reference is.
//
//go:embed migration-losses.txt
var migrationLosses string

// Every word that may describe a line of the report that is not accepted.
//
//go:embed migration-words.txt
var migrationWords string

var (
	migrationLoss = regexp.MustCompile(`^warning: x:([A-Za-z]+)(?:/[a-z0-9]+)?([ :].+)$`)
	// What a 1.x server does itself: it plans these tasks, and drops a block that ended.
	migrationReplanned = regexp.MustCompile(`^[0-9]+ (search indexing tasks were not copied; v1 indexes from its own queue|calendar alarm tasks were not copied; the target schedules alarms when it imports events|internal report tasks were not copied; the internal reports copy schedules their delivery)$`)
	migrationMerge     = regexp.MustCompile(`^[0-9]+ thread merge tasks were not copied`)
	migrationExpired   = regexp.MustCompile(`^expired at [0-9TZ:.+-]+; Stalwart deletes expired (x:)?(BlockedIp|AllowedIp) objects when it starts$`)
	// The marker is in place, but the disk may not keep it.
	errMarkerUnsynced = errors.New("marker")
)

// migrationFailure keeps the CLI result limited to the failed phase.
type migrationFailure struct {
	step  string
	cause error
}

func (failure migrationFailure) Error() string { return failure.step }

func (failure migrationFailure) Unwrap() error { return failure.cause }

type migration struct {
	runtime              bootstrapRuntime
	tool, source, target string
	rerun                bool
	// discarded is set once an earlier run's copy is no longer as it was found.
	discarded *bool
	readOnly  func(string) bool
	disk      migrationDisk
	// log gets the lines that are not accepted, in the words compiled in.
	log io.Writer
}

// migrationDisk is how the target is written: a marker, a tree and a directory.
type migrationDisk struct {
	mark                func(marker, generation string) (bool, error)
	syncTree, syncEntry func(string) error
}

var realDisk = migrationDisk{writeStoreGeneration, syncTree, syncDirectory}

// migrateCommand copies a 0.16.27 store on a read-only volume to a 1.x store on an
// empty one, made for the server in its own image. It reads no credential, and its output names only the failed step.
func migrateCommand(args []string, log io.Writer) int {
	f := flag.NewFlagSet("migrate", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	source := f.String("source", "", "read-only volume of the stopped 0.16.27 server")
	target := f.String("target", "", "new, empty volume")
	var attempt attemptOption
	f.Var(&attempt, "attempt", "the activation that a rerun belongs to")
	rerun := f.Bool("rerun", false, "keep the adopted copy of an earlier run, and discard one that no server served")
	if f.Parse(args) != nil || f.NArg() != 0 || !filepath.IsAbs(*source) || !filepath.IsAbs(*target) || *rerun != (attempt.value != "") {
		_, _ = fmt.Fprintln(log, "Email store migration refused invalid arguments.")
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, timeout := context.WithTimeout(ctx, time.Hour)
	defer timeout()
	release, err := lockVolume(*target)
	if err != nil {
		message, status := migrationResult(false, false, errors.New("target volume"))
		_, _ = fmt.Fprintln(log, message)
		return status
	}
	defer release()
	discarded := false
	if *rerun {
		if v, err := readVolumes(*source, *target); err == nil && v.adopted(attempt.value) {
			return keepAdopted(*target, log)
		}
	}
	claimed, err := migrateStore(ctx, migration{
		runtime: bootstrapRuntime{server: "/usr/local/bin/stalwart", cli: "/usr/local/bin/stalwart-cli",
			url: "http://127.0.0.1:" + bootstrapRecoveryPort, startup: 2 * time.Minute, shutdown: 30 * time.Second},
		tool: "/usr/local/bin/stalwart-migrate", source: filepath.Clean(*source), target: filepath.Clean(*target),
		rerun: *rerun, discarded: &discarded,
		readOnly: func(dir string) bool { return errors.Is(syscall.Access(dir, 2), syscall.EROFS) },
		disk:     realDisk, log: log,
	})
	message, status := migrationResult(claimed, discarded, err)
	if _, err := fmt.Fprintln(log, message); err != nil {
		return migrationUnreported(status)
	}
	return status
}

// keepAdopted ends a later start, which migrates nothing. After an exit 4 it is also the
// look that decides, on a volume that is mounted anew.
func keepAdopted(target string, log io.Writer) int {
	if !hasStore(target) || syncDirectory(target) != nil {
		_, _ = fmt.Fprintln(log, "Email store migration refused at its served volume. Both volumes are unchanged.")
		return 2
	}
	_, _ = fmt.Fprintln(log, "Email store already migrated and adopted; nothing was changed.")
	return 0
}

// migrationUnreported never asks to discard a store that is accepted.
func migrationUnreported(status int) int {
	if status == 0 {
		return 4
	}
	return status
}

// migrationResult ends with 2 when nothing was written but the discard of an earlier
// run's copy, so that the same volumes can be tried again, with 3 when the target must be discarded, and with 4 when the target is
// migrated and verified but the disk may not keep its marker.
func migrationResult(claimed, discarded bool, err error) (string, int) {
	if err == nil {
		return "Email store migrated and verified; the new volume is marked as made by 1.x.", 0
	}
	if errors.Is(err, errMarkerUnsynced) {
		return "Email store migrated and verified, but its marker may not be on the disk. Keep the new volume, run no migration again, mount it anew, and let the setup decide: it accepts the volume or refuses it.", 4
	}
	if claimed {
		return fmt.Sprintf("Email store migration failed at its %s; discard the new volume. The old one is unchanged.", err), 3
	}
	if discarded {
		return fmt.Sprintf("Email store migration refused at its %s. The old volume is unchanged. The new one no longer has what an earlier run left, or has a part of it, and no server may have it; a rerun starts anew.", err), 2
	}
	return fmt.Sprintf("Email store migration refused at its %s. Both volumes are unchanged.", err), 2
}

// migrateStore reports whether it claimed the target. Before that it writes to neither
// volume. After that only the last step makes the target usable.
func migrateStore(ctx context.Context, m migration) (claimed bool, result error) {
	failed := func(step string, causes ...error) (bool, error) {
		return claimed, migrationFailure{step: step, cause: errors.Join(causes...)}
	}
	if !verifyV1Tools(ctx, m.runtime) || verifyToolVersion(ctx, m.tool, migrationToolVersion) != nil {
		return failed("tool versions")
	}
	if !m.sourceAtRest() {
		return failed("source volume")
	}
	if m.rerun && m.discard() != nil || !emptyVolume(m.target) {
		return failed("target volume")
	}
	work, err := os.MkdirTemp("", "private-mail-migration-")
	if err != nil {
		return failed("workspace")
	}
	// SIGKILL leaves it, and it holds what the store holds: /tmp must be memory that
	// ends with the Pod.
	defer func() { _ = os.RemoveAll(work) }()
	source, err := storeConfiguration(work, "source", filepath.Join(m.source, "data"))
	if err != nil {
		return failed("workspace")
	}
	// Every question of the tool about this store has an answer here.
	state := filepath.Join(work, "preparation")
	if answer(state, migrationAnswers) != nil || m.run(ctx, work, "prepare", "--non-interactive", "--source", source, "--state", state) != nil {
		return failed("preparation")
	}
	// A copy of the settings, accounts and queue shows most refusals while nothing is written.
	preview, err := m.preview(ctx, work, source)
	if err != nil {
		return failed("preview", err)
	}
	if preview.loss {
		return failed("report")
	}
	if preview.accounts != preview.listed {
		return failed("account census")
	}
	// Both servers could deliver a message that waits in both stores.
	if preview.queued != 0 {
		return failed("outbound queue")
	}

	marker := filepath.Join(m.target, storeGenerationMarker)
	if claimed, err = m.disk.mark(marker, storeGenerationUnfinished); !claimed {
		return failed("target volume")
	}
	if err != nil || m.disk.syncEntry(m.target) != nil {
		return failed("claim")
	}
	state = filepath.Join(m.target, migrationState)
	target, err := storeConfiguration(work, "target", filepath.Join(m.target, "data"))
	if err != nil || answer(state, migrationAnswers) != nil {
		return failed("claim")
	}
	if m.run(ctx, work, "run", "--final", "--yes", "--verify-full", "--progress-interval", "0", "--source", source, "--target", target, "--state", state) != nil {
		m.unexpectedLoss(ctx, work, state)
		return failed("copy")
	}
	status, err := m.status(ctx, work, state)
	if err != nil || !status.copied() || !status.verified() || !hasStore(m.target) {
		m.unexpectedLoss(ctx, work, state)
		return failed("verification")
	}
	if m.unexpectedLoss(ctx, work, state) {
		return failed("report")
	}
	if !m.sourceAtRest() {
		return failed("source volume")
	}
	next := marker + ".new"
	if _, err = m.disk.mark(next, storeGenerationV1); err != nil || os.RemoveAll(work) != nil {
		return failed("marker")
	}
	// The store is on the disk before the marker that makes it usable. From the rename
	// on, the target is accepted.
	if m.disk.syncTree(m.target) != nil || os.Rename(next, marker) != nil {
		return failed("marker")
	}
	if m.disk.syncEntry(m.target) != nil {
		return claimed, errMarkerUnsynced
	}
	return claimed, nil
}

// sourceAtRest requires an unmarked store that cannot be written and that no server
// on this machine holds open. The tool itself watches for changes before it copies.
func (m migration) sourceAtRest() bool {
	data, err := os.Lstat(filepath.Join(m.source, "data"))
	if err != nil || !data.IsDir() || !m.readOnly(m.source) || !m.readOnly(filepath.Join(m.source, "data")) {
		return false
	}
	if _, err = os.Lstat(filepath.Join(m.source, storeGenerationMarker)); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	return unlocked(m.source)
}

// unlocked says that no server on this machine holds the store open.
func unlocked(volume string) bool {
	file, err := os.Open(filepath.Join(volume, "data", "LOCK")) // #nosec G304 -- inside the volume.
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
	return syscall.FcntlFlock(file.Fd(), syscall.F_GETLK, &lock) == nil && lock.Type == syscall.F_UNLCK
}

// emptyVolume accepts only what a new file system holds, and no link to one.
func emptyVolume(dir string) bool {
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return false
	}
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
		Stats        map[string]*int
	}
}

func (m migration) status(ctx context.Context, work, state string) (migrationStatus, error) {
	var status migrationStatus
	return status, m.read(ctx, work, &status, "status", "--state", state)
}

// stats are those of the only run of a mode, if it succeeded and counted every key.
func (s migrationStatus) stats(mode string, keys ...string) (map[string]int, bool) {
	var found map[string]*int
	for _, run := range s.Runs {
		if run.Mode != mode {
			continue
		}
		if found != nil || run.Status != "ok" || run.Stats == nil {
			return nil, false
		}
		found = run.Stats
	}
	counts := map[string]int{}
	for _, key := range keys {
		if found[key] == nil {
			return nil, false
		}
		counts[key] = *found[key]
	}
	return counts, found != nil
}

// copied says that the final run copied at least one account and lost nothing.
func (s migrationStatus) copied() bool {
	final, ok := s.stats("final", "accounts_full", "accounts_failed", "errors", "objects_skipped")
	return ok && final["accounts_full"] > 0 && final["accounts_failed"] == 0 && final["errors"] == 0 && final["objects_skipped"] == 0
}

// verified says that the tool compared every copied account and found no difference.
func (s migrationStatus) verified() bool {
	final, listed := s.stats("final", "accounts_full")
	verify, ok := s.stats("verify", "accounts_checked", "mismatches", "unexplained")
	return ok && listed && verify["accounts_checked"] == final["accounts_full"] && verify["mismatches"] == 0 && verify["unexplained"] == 0
}

type migrationRow struct {
	Severity, Category, Object, Message string
	Account                             json.RawMessage
}

// accepted says that a line of the report is a reviewed loss, or no loss.
func (r migrationRow) accepted() bool {
	switch {
	case r.Severity == "info" && r.Category == "changed":
		return true
	case len(r.Account) != 0 && string(r.Account) != "null":
		return false
	case r.Severity == "info" && r.Category == "dropped":
		expired := migrationExpired.FindStringSubmatch(r.Message)
		return r.Object == "" && migrationReplanned.MatchString(r.Message) || expired != nil && r.Object == expired[2]
	case r.Severity == "warning":
		line := migrationLoss.FindStringSubmatch(r.Message)
		return line != nil && r.Object == line[1] && slices.Contains(strings.Split(migrationLosses, "\n"), line[1]+line[2])
	}
	return false
}

func (m migration) unexpectedLoss(ctx context.Context, work, state string) bool {
	var rows []migrationRow
	if m.read(ctx, work, &rows, "report", "--state", state) != nil || rows == nil {
		return true
	}
	refused := map[string]int{}
	for _, row := range rows {
		if !row.accepted() {
			refused[row.described()]++
		}
	}
	for _, words := range slices.Sorted(maps.Keys(refused)) {
		_, _ = fmt.Fprintln(m.log, "Not accepted:", refused[words], words)
	}
	return len(refused) != 0
}

// described gives the severity, category, object, scope and reason of a line, each a
// word of the list. The tool's own words, which can be a person's, are never repeated.
func (r migrationRow) described() string {
	scope, reason := "account", "unlisted"
	if len(r.Account) == 0 || string(r.Account) == "null" {
		scope = "global"
	}
	line := migrationLoss.FindStringSubmatch(r.Message)
	switch {
	case migrationMerge.MatchString(r.Message):
		reason = "merge"
	case line != nil && strings.Contains("\n"+migrationLosses, "\n"+line[1]+strings.SplitAfter(line[2], "version)")[0]):
		reason = "value"
	}
	known, words := strings.Fields(migrationWords), []string{r.Severity, r.Category, r.Object, scope, reason}
	for i, word := range words {
		if !slices.Contains(known, word) {
			words[i] = "other"
		}
	}
	return strings.Join(words, " ")
}

type migrationPreview struct {
	queued, accounts, listed int
	loss                     bool
}

// preview copies the settings, accounts and queue into a scratch store and lets the 1.x
// server count there. The tool lists the source's accounts by their change counters,
// not by the account objects that it converts, so an account that it lost shows. Its
// own count of the queue also holds outgoing reports, which may wait.
func (m migration) preview(ctx context.Context, work, source string) (preview migrationPreview, err error) {
	state := filepath.Join(work, "preview-state")
	target, err := storeConfiguration(work, "preview", filepath.Join(work, "preview"))
	if err != nil {
		return preview, err
	}
	if err = answer(state, previewAnswers()); err != nil {
		return preview, err
	}
	if err = m.run(ctx, work, "run", "--final", "--yes", "--progress-interval", "0", "--source", source, "--target", target, "--state", state); err != nil {
		m.unexpectedLoss(ctx, work, state)
		return preview, err
	}
	status, err := m.status(ctx, work, state)
	if err != nil || !status.copied() {
		m.unexpectedLoss(ctx, work, state)
		if err == nil {
			err = errConfiguration
		}
		return preview, err
	}
	final, _ := status.stats("final", "accounts_full")
	preview.listed = final["accounts_full"]
	preview.loss = m.unexpectedLoss(ctx, work, state)
	runtime := m.runtime
	runtime.serverArgs = []string{"--config", target}
	management := recoveryManagement(runtime.url, rand.Text())
	stop, err := startRecovery(ctx, runtime, management, work)
	if err != nil {
		return preview, err
	}
	var failures []error
	for object, count := range map[string]*int{"QueuedMessage": &preview.queued, "Account": &preview.accounts} {
		answered, err := management.call(ctx, object, "query", map[string]any{"limit": 1, "calculateTotal": true})
		total, counted := answered["total"].(float64)
		if err != nil {
			failures = append(failures, err)
		} else if !counted {
			failures = append(failures, errConfiguration)
		}
		*count = int(total)
	}
	return preview, errors.Join(append(failures, stop())...)
}

// previewAnswers are the migration's answers, with nothing of a person's data.
func previewAnswers() []byte {
	lines := bytes.Split(migrationAnswers, []byte("\n"))
	for i, line := range lines {
		if bytes.HasPrefix(line, []byte("include = ")) {
			lines[i] = []byte(`include = ["settings", "principals", "queue"]`)
		}
	}
	return bytes.Join(lines, []byte("\n"))
}

func syncDirectory(path string) error {
	directory, err := os.Open(path) // #nosec G304 -- inside the target volume.
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

// syncTree has every file and directory of a tree on the disk.
func syncTree(root string) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path != root && entry.Name() == "lost+found" && filepath.Dir(path) == root {
			return cmp.Or(err, fs.SkipDir)
		}
		if path == root && !entry.IsDir() {
			return fs.ErrInvalid
		}
		if !entry.IsDir() && !entry.Type().IsRegular() {
			return nil
		}
		return syncDirectory(path)
	})
}
