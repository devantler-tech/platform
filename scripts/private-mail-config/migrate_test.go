package main

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	copiedStatus   = `{"mode":"final","status":"ok","stats":{"accounts_full":3,"accounts_failed":0,"errors":0,"objects_skipped":0}}`
	verifiedStatus = `{"mode":"verify","status":"ok","stats":{"accounts_checked":3,"mismatches":0,"unexplained":0}}`
	// What a queue-only copy records: the verification misses everything left out.
	queueStatus = `{"runs":[{"mode":"verify","status":"failed","stats":{"accounts_checked":3,"mismatches":1,"unexplained":1}},` + copiedStatus + `]}`
	fullStatus  = `{"runs":[` + verifiedStatus + `,` + copiedStatus + `]}`
	knownReport = `[{"severity":"info","category":"changed","object":"x:SpamTag","account":null},
		{"severity":"warning","category":"dropped","object":"Role","account":null},
		{"severity":"warning","category":"changed","object":"Application","account":null}]`
)

// TestMigrationQueueServer is the 1.x server of a migration: it answers its recovery
// administrator with the given file.
func TestMigrationQueueServer(t *testing.T) {
	admin := os.Getenv("STALWART_RECOVERY_ADMIN")
	if os.Getenv("STALWART_RECOVERY_MODE") != "1" || len(os.Args) < 4 || os.Args[len(os.Args)-3] != "queue-server" {
		t.Skip("runs as a migration's server")
	}
	answer, err := os.ReadFile(os.Args[len(os.Args)-1])
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Addr: os.Args[len(os.Args)-2], ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		if user+":"+password != admin || len(password) < 16 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(answer)
	})}
	ended := make(chan os.Signal, 1)
	signal.Notify(ended, syscall.SIGTERM)
	go func() { <-ended; _ = server.Close() }()
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		t.Fatal(err)
	}
}

// TestMigrationLockHolder holds a store open, as a server in another process does.
func TestMigrationLockHolder(t *testing.T) {
	path := os.Getenv("MIGRATION_LOCK")
	if path == "" {
		t.Skip("runs as another process")
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	lock := syscall.Flock_t{Type: syscall.F_WRLCK}
	if err := syscall.FcntlFlock(file.Fd(), syscall.F_SETLK, &lock); err != nil {
		t.Fatal(err)
	}
	_, _ = os.Stdout.WriteString("held\n")
	_, _ = os.Stdin.Read(make([]byte, 1))
	_ = file.Close()
}

func holdLock(t *testing.T, path string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	holder := exec.Command(executable, "-test.run=^TestMigrationLockHolder$")
	holder.Env = append(os.Environ(), "MIGRATION_LOCK="+path)
	output, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	input, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = input.Close(); _ = holder.Wait() })
	held := make([]byte, 5)
	if _, err := output.Read(held); err != nil || string(held) != "held\n" {
		t.Fatal("the store's lock could not be held")
	}
}

type migrationFixture struct {
	migration
	dir string
}

func (f migrationFixture) put(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// log is what the tool was told, one line for each call.
func (f migrationFixture) log() string {
	content, _ := os.ReadFile(filepath.Join(f.dir, "log"))
	return string(content)
}

// during runs commands while the tool copies the store.
func (f migrationFixture) during(t *testing.T, commands string) { f.put(t, "during", commands) }

func migratable(t *testing.T) migrationFixture {
	t.Helper()
	dir := t.TempDir()
	f := migrationFixture{dir: dir, migration: migration{source: filepath.Join(dir, "source"), target: filepath.Join(dir, "target"), tool: filepath.Join(dir, "migrate"),
		readOnly: func(path string) bool { _, err := os.Lstat(filepath.Join(path, "writable")); return os.IsNotExist(err) }}}
	for _, path := range []string{f.source, filepath.Join(f.source, "data"), f.target} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	server, cli := matchedTools(t, "1.2.1").write(t, "printf '%s' \"$*\" > '"+dir+"/served'\nexec '"+executable+"' '-test.run=^TestMigrationQueueServer$' queue-server '"+address+"' '"+dir+"/queue.json'")
	f.runtime = bootstrapRuntime{server: server, cli: cli, url: "http://" + address, startup: 10 * time.Second, shutdown: 5 * time.Second}
	f.put(t, "source/data/LOCK", "")
	f.put(t, "queue.json", `{"methodResponses":[["x:QueuedMessage/query",{"ids":[],"total":0},"verify"]]}`)
	f.put(t, "version", migrationToolVersion+"\n")
	f.put(t, "status-queue", queueStatus)
	f.put(t, "status-full", fullStatus)
	f.put(t, "report", knownReport)
	tool := `#!/bin/sh
dir='` + dir + `'
[ "$1" != --version ] || { cat "$dir/version"; exit; }
printf '%s\n' "$*" >>"$dir/log"
command=$1; shift
while [ "$#" -gt 0 ]; do case "$1" in --state) state=$2 ;; --target) target=$2 ;; esac; shift; done
kind=full
grep -q '^include = \["queue"\]$' "$state/answers.toml" && kind=queue
grep -q 'http_forwarded' "$state/answers.toml" || exit 9
case "$command" in
  prepare) [ ! -e "$dir/fail-prepare" ] ;;
  run)
    path=$(sed 's/.*"path":"\([^"]*\)".*/\1/' "$target")
    mkdir "$path" && echo copy >"$path/copied"
    if [ "$kind" = queue ]; then exit 1; fi
    cat "$dir/target/.private-mail-store-generation" >"$dir/marker-while-copying"
    [ ! -e "$dir/during" ] || . "$dir/during"
    ;;
  status) cat "$dir/status-$kind" ;;
  report) cat "$dir/report" && [ ! -e "$dir/fail-report" ] ;;
esac
`
	if err := os.WriteFile(f.tool, []byte(tool), 0700); err != nil { // #nosec G306 -- an executable fixture.
		t.Fatal(err)
	}
	return f
}

func volumeFiles(t *testing.T, dir string) string {
	t.Helper()
	var files strings.Builder
	if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		files.WriteString(path + " " + entry.Type().String())
		if entry.Type().IsRegular() {
			content, err := os.ReadFile(path) // #nosec G304 -- the fixture's own file.
			if err != nil {
				return err
			}
			files.WriteString(" " + string(content))
		}
		files.WriteString("\n")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return files.String()
}

func TestMigrationMarksAVerifiedStoreLast(t *testing.T) {
	f := migratable(t)
	if err := os.Mkdir(filepath.Join(f.target, "lost+found"), 0700); err != nil {
		t.Fatal(err)
	}
	before := volumeFiles(t, f.source)
	if claimed, err := migrateStore(context.Background(), f.migration); err != nil || !claimed {
		t.Fatalf("a migratable store was refused: %v", err)
	}
	marker, err := os.ReadFile(filepath.Join(f.target, storeGenerationMarker))
	if err != nil || string(marker) != storeGenerationV1 {
		t.Fatal("the migrated store is not marked")
	}
	if copying, err := os.ReadFile(filepath.Join(f.dir, "marker-while-copying")); err != nil || string(copying) != storeGenerationUnfinished {
		t.Fatal("the target was usable while the store was copied")
	}
	if volumeFiles(t, f.source) != before {
		t.Fatal("the source changed")
	}
	answers, err := os.ReadFile(filepath.Join(f.target, migrationState, "answers.toml"))
	if err != nil || string(answers) != string(migrationAnswers) {
		t.Fatal("the state that a rollback needs is not kept")
	}
	log := strings.Split(strings.TrimSpace(f.log()), "\n")
	var final []string
	for _, line := range log {
		if strings.HasPrefix(line, "run ") {
			final = append(final, line)
		}
	}
	if len(final) != 2 || !strings.HasPrefix(final[1], "run --final --yes --verify-full ") || !strings.HasPrefix(log[0], "prepare --non-interactive ") {
		t.Fatalf("the tool was told otherwise: %q", log)
	}
	for _, unsafe := range []string{"--allow-errors", "--force-after-final", "--allow-mass-removal", "--exclude", "--include"} {
		if strings.Contains(f.log(), unsafe) {
			t.Fatalf("the tool was told %s", unsafe)
		}
	}
	served, err := os.ReadFile(filepath.Join(f.dir, "served"))
	if err != nil || !strings.HasPrefix(string(served), "--config ") || !strings.HasSuffix(string(served), "/queue.json") || strings.Contains(string(served), f.target) {
		t.Fatalf("the server opened another store than the scratch one: %q", served)
	}
	// Once more: the result is not an empty volume.
	if claimed, err := migrateStore(context.Background(), f.migration); err == nil || claimed || err.Error() != "target volume" {
		t.Fatal("a migrated store was migrated over")
	}
}

func TestMigrationRefusesBeforeItWritesToEitherVolume(t *testing.T) {
	write := func(name, content string) func(*testing.T, *migrationFixture) {
		return func(t *testing.T, f *migrationFixture) { f.put(t, name, content) }
	}
	link := func(to, name string) func(*testing.T, *migrationFixture) {
		return func(t *testing.T, f *migrationFixture) {
			if err := os.Symlink(to, filepath.Join(f.dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	queue := func(answer string) func(*testing.T, *migrationFixture) { return write("queue.json", answer) }
	for _, tc := range []struct {
		name, step string
		arrange    func(*testing.T, *migrationFixture)
	}{
		{"another tool", "tool versions", write("version", "stalwart-migrate 1.0.9\n")},
		{"an unnamed tool", "tool versions", write("version", "1.0.8\n")},
		{"another server", "tool versions", func(t *testing.T, f *migrationFixture) {
			f.runtime.server, f.runtime.cli = matchedTools(t, "0.16.27").write(t, "exit 1")
		}},
		{"a writable source", "source volume", write("source/writable", "")},
		{"a marked source", "source volume", write("source/"+storeGenerationMarker, storeGenerationV1)},
		{"a source with a linked marker", "source volume", link("missing", "source/"+storeGenerationMarker)},
		{"no source store", "source volume", func(t *testing.T, f *migrationFixture) { _ = os.RemoveAll(filepath.Join(f.source, "data")) }},
		{"a linked source store", "source volume", func(t *testing.T, f *migrationFixture) {
			if err := os.Rename(filepath.Join(f.source, "data"), filepath.Join(f.source, "moved")); err != nil {
				t.Fatal(err)
			}
			link("moved", "source/data")(t, f)
		}},
		{"no source lock", "source volume", func(t *testing.T, f *migrationFixture) { _ = os.Remove(filepath.Join(f.source, "data", "LOCK")) }},
		{"a server on the source", "source volume", func(t *testing.T, f *migrationFixture) { holdLock(t, filepath.Join(f.source, "data", "LOCK")) }},
		{"no target", "target volume", func(t *testing.T, f *migrationFixture) { _ = os.Remove(f.target); f.target += "-missing" }},
		{"a target with a file", "target volume", write("target/file", "")},
		{"a target with a hidden file", "target volume", write("target/.file", "")},
		{"a target with a file named lost+found", "target volume", write("target/lost+found", "")},
		{"a target with a linked lost+found", "target volume", link("..", "target/lost+found")},
		{"a marked target", "target volume", write("target/"+storeGenerationMarker, storeGenerationV1)},
		{"an interrupted run", "target volume", write("target/"+storeGenerationMarker, storeGenerationUnfinished)},
		{"the source as the target", "target volume", func(_ *testing.T, f *migrationFixture) { f.target = f.source }},
		{"an open question", "preparation", write("fail-prepare", "")},
		{"a queued message", "outbound queue", queue(`{"methodResponses":[["x:QueuedMessage/query",{"ids":["a"],"total":1},"verify"]]}`)},
		{"an uncounted queue", "outbound queue", queue(`{"methodResponses":[["x:QueuedMessage/query",{"ids":[]},"verify"]]}`)},
		{"a refused queue count", "outbound queue", queue(`{"methodResponses":[["error",{"type":"forbidden"},"verify"]]}`)},
		{"a queue that was not copied", "outbound queue", write("status-queue", strings.Replace(queueStatus, `"errors":0`, `"errors":1`, 1))},
		{"an unrecorded queue copy", "outbound queue", write("status-queue", `{"runs":[]}`)},
		{"a server that does not start", "outbound queue", func(t *testing.T, f *migrationFixture) {
			f.runtime.server, f.runtime.cli = matchedTools(t, "1.2.1").write(t, "exit 1")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := migratable(t)
			tc.arrange(t, &f)
			source, target := volumeFiles(t, f.source), ""
			if _, err := os.Lstat(f.target); err == nil {
				target = volumeFiles(t, f.target)
			}
			claimed, err := migrateStore(context.Background(), f.migration)
			if err == nil || claimed || err.Error() != tc.step {
				t.Fatalf("claimed = %v, refused at %v, want %s", claimed, err, tc.step)
			}
			if volumeFiles(t, f.source) != source || target != "" && volumeFiles(t, f.target) != target || strings.Contains(f.log(), "--verify-full") {
				t.Fatal("a refused migration wrote to a volume")
			}
		})
	}
}

func TestMigrationNeverMarksAnUnverifiedStore(t *testing.T) {
	status := func(runs ...string) string { return `{"runs":[` + strings.Join(runs, ",") + `]}` }
	row := func(severity, category, object, account string) string {
		return `[{"severity":"` + severity + `","category":"` + category + `","object":"` + object + `","account":` + account + `}]`
	}
	swap := func(run, from, to string) string { return strings.Replace(run, from, to, 1) }
	for _, tc := range []struct{ name, step, file, content string }{
		{"a failed copy", "copy", "during", "exit 1"},
		{"a source marked while it was copied", "source volume", "during", `echo 1 >"$dir/source/` + storeGenerationMarker + `"`},
		{"a source writable while it was copied", "source volume", "during", `: >"$dir/source/writable"`},
		{"a file in the new marker's place", "marker", "during", `: >"$dir/target/` + storeGenerationMarker + `.new"`},
		{"no record", "verification", "status-full", ``},
		{"no runs", "verification", "status-full", `{}`},
		{"no verification", "verification", "status-full", status(copiedStatus)},
		{"no copy", "verification", "status-full", status(verifiedStatus)},
		{"two copies", "verification", "status-full", status(verifiedStatus, copiedStatus, copiedStatus)},
		{"a failed final run", "verification", "status-full", status(verifiedStatus, swap(copiedStatus, `"ok"`, `"failed"`))},
		{"a failed verification", "verification", "status-full", status(swap(verifiedStatus, `"ok"`, `"failed"`), copiedStatus)},
		{"no account", "verification", "status-full", status(swap(verifiedStatus, `:3`, `:0`), swap(copiedStatus, `:3`, `:0`))},
		{"an unverified account", "verification", "status-full", status(swap(verifiedStatus, `:3`, `:2`), copiedStatus)},
		{"a failed account", "verification", "status-full", status(verifiedStatus, swap(copiedStatus, `"accounts_failed":0`, `"accounts_failed":1`))},
		{"an error", "verification", "status-full", status(verifiedStatus, swap(copiedStatus, `"errors":0`, `"errors":1`))},
		{"a skipped object", "verification", "status-full", status(verifiedStatus, swap(copiedStatus, `"objects_skipped":0`, `"objects_skipped":1`))},
		{"a mismatch", "verification", "status-full", status(swap(verifiedStatus, `"mismatches":0`, `"mismatches":1`), copiedStatus)},
		{"an unexplained mismatch", "verification", "status-full", status(swap(verifiedStatus, `"unexplained":0`, `"unexplained":1`), copiedStatus)},
		{"uncounted errors", "verification", "status-full", status(verifiedStatus, swap(copiedStatus, `"errors":0,`, ``))},
		{"uncounted mismatches", "verification", "status-full", status(swap(verifiedStatus, `"mismatches":0,`, ``), copiedStatus)},
		{"no report", "report", "report", ``},
		{"a failed report", "report", "fail-report", ``},
		{"a null report", "report", "report", `null`},
		{"an error in the report", "report", "report", row("error", "dropped", "Role", "null")},
		{"a mismatch in the report", "report", "report", row("verify", "mismatch", "Email", "3")},
		{"lost mail", "report", "report", row("warning", "skipped", "Email", "3")},
		{"an unknown loss", "report", "report", row("warning", "dropped", "PublicKey", "null")},
		{"an unknown change", "report", "report", row("warning", "changed", "Account", "null")},
		{"a known loss in an account", "report", "report", row("warning", "dropped", "Role", "3")},
		{"a severity it does not know", "report", "report", row("notice", "dropped", "Role", "null")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := migratable(t)
			f.put(t, tc.file, tc.content)
			claimed, err := migrateStore(context.Background(), f.migration)
			if err == nil || !claimed || err.Error() != tc.step {
				t.Fatalf("claimed = %v, failed at %v, want %s", claimed, err, tc.step)
			}
			marker, err := os.ReadFile(filepath.Join(f.target, storeGenerationMarker))
			if err != nil || string(marker) != storeGenerationUnfinished {
				t.Fatal("a store that is not verified can be used")
			}
			_ = os.Remove(filepath.Join(f.source, storeGenerationMarker))
			_ = os.Remove(filepath.Join(f.source, "writable"))
			if claimed, err := migrateStore(context.Background(), f.migration); claimed || err == nil || err.Error() != "target volume" {
				t.Fatal("the next run accepted an unfinished target")
			}
		})
	}
}

// A run that is ended while the tool copies leaves what every later start refuses.
func TestMigrationEndedWhileCopyingLeavesAnUnusableTarget(t *testing.T) {
	f := migratable(t)
	f.during(t, "sleep 30")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Lstat(filepath.Join(f.dir, "marker-while-copying")); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if claimed, err := migrateStore(ctx, f.migration); err == nil || !claimed {
		t.Fatal("an ended migration succeeded")
	}
	if marker, _ := os.ReadFile(filepath.Join(f.target, storeGenerationMarker)); string(marker) != storeGenerationUnfinished {
		t.Fatal("an ended migration left a usable target")
	}
}

func TestMigrationCommandNamesOnlyTheStep(t *testing.T) {
	for _, args := range [][]string{{}, {"--source", "/a"}, {"--target", "/b"}, {"--source", "a", "--target", "/b"}, {"--source", "/a", "--target", "b"}, {"--source", "/a", "--target", "/b", "extra"}, {"--other"}} {
		var log strings.Builder
		if command(append([]string{"migrate"}, args...), &log) != 2 || log.String() != "Email store migration refused invalid arguments.\n" {
			t.Fatalf("arguments %q were accepted", args)
		}
	}
	var log strings.Builder
	if command([]string{"migrate", "--source", t.TempDir(), "--target", t.TempDir()}, &log) != 2 ||
		log.String() != "Email store migration refused at its tool versions. Both volumes are unchanged.\n" {
		t.Fatalf("a migration without its tools ended otherwise: %s", log.String())
	}
}

func TestMigrationTellsARefusalFromAFailure(t *testing.T) {
	for want, result := range map[int]struct {
		claimed bool
		err     error
		message string
	}{
		0: {true, nil, "migrated and verified"},
		2: {false, errors.New("step"), "refused at its step. Both volumes are unchanged."},
		3: {true, errors.New("step"), "failed at its step; discard the new volume."},
	} {
		if message, status := migrationResult(result.claimed, result.err); status != want || !strings.Contains(message, result.message) {
			t.Fatalf("ended with %d: %s", status, message)
		}
	}
}
