package main

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	copiedStatus   = `{"mode":"final","status":"ok","stats":{"accounts_full":3,"accounts_failed":0,"errors":0,"objects_skipped":0}}`
	verifiedStatus = `{"mode":"verify","status":"ok","stats":{"accounts_checked":3,"mismatches":0,"unexplained":0}}`
	fullStatus     = `{"runs":[` + verifiedStatus + `,` + copiedStatus + `]}`
	knownReport    = `[{"severity":"info","category":"changed","object":"x:SpamTag","account":null,"message":"tag added"},
		{"severity":"info","category":"dropped","object":null,"account":null,"message":"2 calendar alarm tasks were not copied; the target schedules alarms when it imports events"},
		{"severity":"info","category":"dropped","object":"BlockedIp","account":null,"message":"expired at 2026-11-30T00:00:00Z; Stalwart deletes expired x:BlockedIp objects when it starts"},
		{"severity":"warning","category":"dropped","object":"Role","account":null,"message":"warning: x:Role/b enabledPermissions/sysLogCreate: dropped (no equivalent in the target version)"},
		{"severity":"warning","category":"changed","object":"Application","account":null,"message":"warning: x:Application/jq0 resourceUrl: webui_custom_bundle: custom application bundle URL kept; if it is a WebUI build, v1 only loads WebUI major version 2 and does not serve an older one"},
		{"severity":"warning","category":"dropped","object":"SystemSettings","account":null,"message":"warning: x:SystemSettings threadPoolSize: dropped (no equivalent in the target version)"},
		{"severity":"warning","category":"dropped","object":"SpamTag","account":null,"message":"warning: x:SpamTag/jq0: dropped (no equivalent in the target version), was {\"@type\":\"Score\",\"score\":3.0,\"tag\":\"LLM_HARMFUL_HIGH\"}"}]`
)

// TestMigrationQueueServer is the 1.x server of a migration: it answers its recovery
// administrator with the given file.
func TestMigrationQueueServer(t *testing.T) {
	admin := os.Getenv("STALWART_RECOVERY_ADMIN")
	if os.Getenv("STALWART_RECOVERY_MODE") != "1" || len(os.Args) < 3 || os.Args[len(os.Args)-2] != "queue-server" {
		t.Skip("runs as a migration's server")
	}
	// exec.Cmd passes the reserved socket as its first extra file.
	const socket = 3
	file := os.NewFile(socket, "migration preview socket")
	defer func() { _ = file.Close() }()
	if err := syscall.Listen(socket, 16); err != nil {
		t.Fatal(err)
	}
	listener, err := net.FileListener(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	answers := map[string][]byte{}
	for _, object := range []string{"QueuedMessage", "Account"} {
		answer, err := os.ReadFile(os.Args[len(os.Args)-1] + object)
		if err != nil {
			t.Fatal(err)
		}
		answers[object] = answer
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		if user+":"+password != admin || len(password) < 16 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		for object, answer := range answers {
			if strings.Contains(string(body), "\"x:"+object+"/query\"") {
				_, _ = w.Write(answer)
			}
		}
	})}
	ended := make(chan os.Signal, 1)
	signal.Notify(ended, syscall.SIGTERM)
	go func() {
		<-ended
		// A server told never to end leaves the caller only its deadline.
		if _, err := os.Lstat(os.Args[len(os.Args)-1] + "never-ends"); err == nil {
			return
		}
		_ = server.Close()
	}()
	if err := server.Serve(listener); err != http.ErrServerClosed {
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

const (
	nothingQueued = `{"methodResponses":[["x:QueuedMessage/query",{"ids":[],"total":0},"verify"]]}`
	threeAccounts = `{"methodResponses":[["x:Account/query",{"ids":["b"],"total":3},"verify"]]}`
)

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

// Reserve the port without listening. The readiness probe must still get a
// connection refusal until the recovery process starts serving.
func reserveMigrationPort(t *testing.T) (string, *os.File) {
	t.Helper()
	syscall.ForkLock.RLock()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, syscall.IPPROTO_TCP)
	if err == nil {
		syscall.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(fd), "migration preview socket")
	t.Cleanup(func() { _ = file.Close() })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	local, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := local.(*syscall.SockaddrInet4)
	if !ok {
		t.Fatalf("unexpected address %T", local)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(addr.Port)), file
}

func migratable(t *testing.T) migrationFixture {
	t.Helper()
	dir := t.TempDir()
	f := migrationFixture{dir: dir, migration: migration{source: filepath.Join(dir, "source"), target: filepath.Join(dir, "target"), tool: filepath.Join(dir, "migrate"),
		readOnly: func(path string) bool { _, err := os.Lstat(filepath.Join(path, "writable")); return os.IsNotExist(err) }, disk: realDisk, log: io.Discard}}
	for _, path := range []string{f.source, filepath.Join(f.source, "data"), f.target} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	address, socket := reserveMigrationPort(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	server, cli := matchedTools(t, "1.2.1").write(t, "printf '%s' \"$*\" > '"+dir+"/served'\nexec '"+executable+"' '-test.run=^TestMigrationQueueServer$' queue-server '"+dir+"/answer-'")
	f.runtime = bootstrapRuntime{
		server: server, cli: cli, url: "http://" + address, serverFiles: []*os.File{socket},
		startup: 10 * time.Second, shutdown: 5 * time.Second,
	}
	f.put(t, "source/data/LOCK", "")
	f.put(t, "answer-QueuedMessage", nothingQueued)
	f.put(t, "answer-Account", threeAccounts)
	f.put(t, "version", migrationToolVersion+"\n")
	f.put(t, "status-preview", fullStatus)
	f.put(t, "status-full", fullStatus)
	f.put(t, "report-full", knownReport)
	f.put(t, "report-preview", knownReport)
	tool := `#!/bin/sh
dir='` + dir + `'
[ "$1" != --version ] || { cat "$dir/version"; exit; }
printf '%s\n' "$*" >>"$dir/log"
command=$1; shift
while [ "$#" -gt 0 ]; do case "$1" in --state) state=$2 ;; --target) target=$2 ;; esac; shift; done
kind=full
grep -q '^include = \["settings", "principals", "queue"\]$' "$state/answers.toml" && kind=preview
grep -q 'http_forwarded' "$state/answers.toml" || exit 9
case "$command" in
  prepare) [ ! -e "$dir/fail-prepare" ] ;;
  run)
    path=$(sed 's/.*"path":"\([^"]*\)".*/\1/' "$target")
    mkdir "$path" && echo copy >"$path/copied" && echo MANIFEST-000001 >"$path/CURRENT"
    if [ "$kind" = preview ]; then [ ! -e "$dir/fail-preview" ]; exit; fi
    cat "$dir/target/.private-mail-store-generation" >"$dir/marker-while-copying"
    [ ! -e "$dir/during" ] || . "$dir/during"
    ;;
  status) cat "$dir/status-$kind" ;;
  report) cat "$dir/report-$kind" && [ ! -e "$dir/fail-report-$kind" ] ;;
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
	if err != nil || !strings.HasPrefix(string(served), "--config ") || !strings.HasSuffix(string(served), "/preview.json") || strings.Contains(string(served), f.target) {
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
	queue := func(answer string) func(*testing.T, *migrationFixture) {
		return write("answer-QueuedMessage", answer)
	}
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
		{"a writable source store", "source volume", write("source/data/writable", "")},
		{"a marked source", "source volume", write("source/"+storeGenerationMarker, storeGenerationV1)},
		{"a source with a linked marker", "source volume", link("missing", "source/"+storeGenerationMarker)},
		{"no source store", "source volume", func(_ *testing.T, f *migrationFixture) { _ = os.RemoveAll(filepath.Join(f.source, "data")) }},
		{"a linked source store", "source volume", func(t *testing.T, f *migrationFixture) {
			if err := os.Rename(filepath.Join(f.source, "data"), filepath.Join(f.source, "moved")); err != nil {
				t.Fatal(err)
			}
			link("moved", "source/data")(t, f)
		}},
		{"no source lock", "source volume", func(_ *testing.T, f *migrationFixture) { _ = os.Remove(filepath.Join(f.source, "data", "LOCK")) }},
		{"a server on the source", "source volume", func(t *testing.T, f *migrationFixture) { holdLock(t, filepath.Join(f.source, "data", "LOCK")) }},
		{"no target", "target volume", func(_ *testing.T, f *migrationFixture) { _ = os.Remove(f.target); f.target += "-missing" }},
		{"a target with a file", "target volume", write("target/file", "")},
		{"a target with a hidden file", "target volume", write("target/.file", "")},
		{"a target that is a link", "target volume", func(t *testing.T, f *migrationFixture) {
			if err := os.Symlink(f.target, f.target+"-link"); err != nil {
				t.Fatal(err)
			}
			f.target += "-link"
		}},
		{"a target with a file named lost+found", "target volume", write("target/lost+found", "")},
		{"a target with a linked lost+found", "target volume", link("..", "target/lost+found")},
		{"a marked target", "target volume", write("target/"+storeGenerationMarker, storeGenerationV1)},
		{"an interrupted run", "target volume", write("target/"+storeGenerationMarker, storeGenerationUnfinished)},
		{"the source as the target", "target volume", func(_ *testing.T, f *migrationFixture) { f.target = f.source }},
		{"an open question", "preparation", write("fail-prepare", "")},
		{"a queued message", "outbound queue", queue(`{"methodResponses":[["x:QueuedMessage/query",{"ids":["a"],"total":1},"verify"]]}`)},
		{"an uncounted queue", "preview", queue(`{"methodResponses":[["x:QueuedMessage/query",{"ids":[]},"verify"]]}`)},
		{"a refused queue count", "preview", queue(`{"methodResponses":[["error",{"type":"forbidden"},"verify"]]}`)},
		{"a lost account", "account census", write("answer-Account", strings.Replace(threeAccounts, "3", "2", 1))},
		{"an account too many", "account census", write("answer-Account", strings.Replace(threeAccounts, "3", "4", 1))},
		{"uncounted accounts", "preview", write("answer-Account", strings.Replace(threeAccounts, `,"total":3`, ``, 1))},
		{"a failed preview", "preview", write("fail-preview", "")},
		{"a preview with an error", "preview", write("status-preview", strings.Replace(fullStatus, `"errors":0`, `"errors":1`, 1))},
		{"an unrecorded preview", "preview", write("status-preview", `{"runs":[]}`)},
		{"a loss in the preview", "report", write("report-preview", `[{"severity":"warning","category":"dropped","object":"Account","account":null,"message":"warning: x:Account/f: dropped (x:Account/b has the same unique key name \"a\" in the target version and is kept)"}]`)},
		{"no report of the preview", "report", write("fail-report-preview", "")},
		{"a server that does not start", "preview", func(t *testing.T, f *migrationFixture) {
			f.runtime.server, f.runtime.cli = matchedTools(t, "1.2.1").write(t, "exit 1")
		}},
		{"a server that does not end cleanly", "preview", func(t *testing.T, f *migrationFixture) {
			f.put(t, "answer-never-ends", "")
			f.runtime.shutdown = 50 * time.Millisecond
		}},
		{"a target that cannot be marked", "target volume", func(_ *testing.T, f *migrationFixture) {
			f.disk.mark = func(string, string) (bool, error) { return false, errConfiguration }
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

func TestMigrationPreviewKeepsExitErrorPrivate(t *testing.T) {
	for _, command := range []string{"run", "status"} {
		t.Run(command, func(t *testing.T) {
			f := migratable(t)
			if command == "run" {
				f.put(t, "fail-preview", "")
			} else if err := os.Remove(filepath.Join(f.dir, "status-preview")); err != nil {
				t.Fatal(err)
			}
			claimed, err := migrateStore(context.Background(), f.migration)
			if claimed || err == nil || err.Error() != "preview" {
				t.Fatalf("claimed = %v, refused at %v, want an unclaimed preview refusal", claimed, err)
			}
			const want = "Email store migration refused at its preview. Both volumes are unchanged."
			if message, status := migrationResult(claimed, false, err); message != want || status != 2 {
				t.Fatalf("migration result = %q, %d, want %q, 2", message, status, want)
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("underlying preview error = %v, want exit status 1", exit)
			}
		})
	}
}

func TestMigrationNeverMarksAnUnverifiedStore(t *testing.T) {
	status := func(runs ...string) string { return `{"runs":[` + strings.Join(runs, ",") + `]}` }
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
		{"no report", "report", "report-full", ``},
		{"a failed report", "report", "fail-report-full", ``},
		{"a null report", "report", "report-full", `null`},
		{"a loss in the report", "report", "report-full", `[{"severity":"warning","category":"dropped","object":"Role","account":null,"message":"warning: x:Role/b: dropped (invalid value)"}]`},
		{"null errors", "verification", "status-full", status(verifiedStatus, swap(copiedStatus, `"errors":0`, `"errors":null`))},
		{"null skipped objects", "verification", "status-full", status(verifiedStatus, swap(copiedStatus, `"objects_skipped":0`, `"objects_skipped":null`))},
		{"null mismatches", "verification", "status-full", status(swap(verifiedStatus, `"mismatches":0`, `"mismatches":null`), copiedStatus)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := migratable(t)
			f.put(t, tc.file, tc.content)
			claimed, err := migrateStore(context.Background(), f.migration)
			if err == nil || !claimed || err.Error() != tc.step {
				t.Fatalf("claimed = %v, failed at %v (cause: %v), want %s", claimed, err, errors.Unwrap(err), tc.step)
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
		4: {true, errMarkerUnsynced, "Keep the new volume, run no migration again, mount it anew, and let the setup decide"},
	} {
		if message, status := migrationResult(result.claimed, false, result.err); status != want || !strings.Contains(message, result.message) {
			t.Fatalf("ended with %d: %s", status, message)
		}
		unreported := map[int]int{0: 4, 2: 2, 3: 3, 4: 4}
		if migrationUnreported(want) != unreported[want] {
			t.Fatalf("a result of %d that could not be reported ends with %d", want, migrationUnreported(want))
		}
	}
}

// Each line is the tool's own, or what it would print for a loss that is not reviewed.
func TestMigrationAcceptsOnlyReviewedLosses(t *testing.T) {
	lost := func(object, rest string) migrationRow {
		return migrationRow{Severity: "warning", Category: "dropped", Object: object, Message: "warning: x:" + object + rest, Account: []byte("null")}
	}
	const gone = ": dropped (no equivalent in the target version)"
	permission := lost("Account", "/d permissions/enabledPermissions/sysArchivedItemCreate"+gone)
	if !permission.accepted() {
		t.Fatal("a reviewed loss was refused")
	}
	lines := strings.Split(strings.TrimSpace(migrationLosses), "\n")
	if len(lines) != 61 || !slices.IsSorted(lines) {
		t.Fatalf("the list holds %d lines; review every change of it", len(lines))
	}
	whole := 0
	for _, line := range lines {
		object, rest, _ := strings.Cut(line, " ")
		if strings.HasSuffix(object, ":") {
			whole++
			if object != "SpamTag:" || !strings.Contains(rest, `"tag":"LLM_`) {
				t.Errorf("a whole object is accepted as lost: %s", line)
			}
		}
		if strings.Contains(rest, "reference") || !strings.Contains(rest, "dropped (no equivalent in the target version)") && object != "Application" {
			t.Errorf("an unreviewed kind of loss is accepted: %s", line)
		}
	}
	if whole != 12 {
		t.Errorf("%d whole objects are accepted as lost", whole)
	}
	for name, row := range map[string]migrationRow{
		"a whole account":                   lost("Account", "/f"+gone),
		"an account's duplicate key":        lost("Account", "/f: dropped (x:Account/b has the same unique key name \"a\" in the target version and is kept)"),
		"an account without its key":        lost("Account", "/f: dropped (its unique key is absent or has no equivalent in the target version)"),
		"an orphaned object":                lost("Account", "/f: dropped (its owner x:Account/b is not listed by the source)"),
		"a merged role":                     lost("Role", "/f: dropped (merged into x:Role/b, which has the same unique key description \"a\" in the target version; it was a)"),
		"a whole role":                      lost("Role", "/f"+gone),
		"an invalid credential":             lost("Account", "/d credentials/1/secret: dropped (invalid value), was \"****\""),
		"a lost credential":                 lost("Account", "/d credentials/1"+gone),
		"a cleared reference":               lost("Account", "/d roles/roleIds/b: reference to x:Role/b removed (target not migrated)"),
		"a reference out of a tenant":       lost("Account", "/d domainId: reference to x:Domain/b removed (it is not in the same tenant, which v1 requires)"),
		"another permission":                lost("Account", "/d permissions/enabledPermissions/jmapEmailGet"+gone),
		"a disabled permission":             lost("Account", "/d permissions/disabledPermissions/sysArchivedItemCreate"+gone),
		"a role's permission of an account": lost("Account", "/d permissions/enabledPermissions/sysLogCreate"+gone),
		"another setting":                   lost("SystemSettings", " defaultDomainId"+gone),
		"another interpreter setting":       lost("SieveSystemInterpreter", " maxRedirects"+gone),
		"another value":                     lost("SieveSystemInterpreter", " duplicateExpiry"+gone+", was 1"),
		"an unknown object":                 lost("PublicKey", "/b key"+gone),
		"a whole spam tag":                  lost("SpamTag", "/b"+gone+`, was {"@type":"Score","score":3.0,"tag":"OTHER"}`),
		"another bundle":                    lost("Application", "/b urlPrefix"+gone),
		"more than one line":                lost("Account", "/d permissions/enabledPermissions/sysArchivedItemCreate"+gone+"\nx"),
		"an unreadable object":              {Severity: "warning", Category: "skipped", Object: "Account", Message: "the object cannot be read", Account: []byte("null")},
		"an ended account":                  {Severity: "info", Category: "dropped", Object: "Account", Message: "expired at 2026-11-30T00:00:00Z; Stalwart deletes expired x:Account objects when it starts"},
		"an ended certificate":              {Severity: "info", Category: "dropped", Object: "Certificate", Message: "expired at 2026-11-30T00:00:00Z; Stalwart deletes expired x:Certificate objects when it starts"},
		"a task that is lost":               {Severity: "info", Category: "dropped", Message: "1 internal report tasks were not copied; the queue category, which holds the internal reports, is excluded"},
		"a replanned task of an object":     {Severity: "info", Category: "dropped", Object: "Account", Message: "1 search indexing tasks were not copied; v1 indexes from its own queue"},
		"an ended block of another object":  {Severity: "info", Category: "dropped", Object: "Account", Message: "expired at 2026-11-30T00:00:00Z; Stalwart deletes expired x:BlockedIp objects when it starts"},
		"a line inside another":             {Severity: "warning", Category: "dropped", Object: "Account", Message: "x:Account/f lost; " + permission.Message, Account: []byte("null")},
		"another kind of notice":            {Severity: "info", Category: "skipped", Message: "x"},
		"an unknown severity":               {Severity: "notice", Category: "changed"},
	} {
		if row.accepted() {
			t.Errorf("%s is accepted as lost", name)
		}
	}
	for name, change := range map[string]func(*migrationRow){
		"in an account":     func(r *migrationRow) { r.Account = []byte("3") },
		"as an error":       func(r *migrationRow) { r.Severity = "error" },
		"as a mismatch":     func(r *migrationRow) { r.Severity = "verify" },
		"of another object": func(r *migrationRow) { r.Object = "Role" },
		"without an object": func(r *migrationRow) { r.Object = "" },
	} {
		row := permission
		if change(&row); row.accepted() {
			t.Errorf("a reviewed loss is accepted %s", name)
		}
	}
}

// What the disk refuses: before the marker of the target is in place the target is to be
// discarded, and from then on it never is.
// Whatever the tool prints, only words of the list and counts come out.
func TestMigrationDescribesARefusedLineInItsOwnWords(t *testing.T) {
	lost := func(object, rest string) migrationRow {
		return migrationRow{Severity: "warning", Category: "dropped", Object: object, Message: "warning: x:" + object + rest}
	}
	const gone = ": dropped (no equivalent in the target version)"
	for want, row := range map[string]migrationRow{
		"warning dropped SieveSystemInterpreter global value": lost("SieveSystemInterpreter", " duplicateExpiry"+gone+", was 1"),
		"warning dropped SystemSettings global unlisted":      lost("SystemSettings", " defaultDomainId"+gone),
		"warning changed other global unlisted":               {Severity: "warning", Category: "changed", Object: "Settings", Message: "warning: x:Settings threadPoolSize" + gone},
		"warning dropped Account global unlisted":             lost("Account", "/b"+gone),
		"warning dropped other account merge":                 {Severity: "warning", Category: "dropped", Account: []byte("3"), Message: "2 thread merge tasks were not copied: v1 cannot"},
		"warning dropped other global unlisted":               {Severity: "warning", Category: "dropped", Account: []byte("null"), Message: "x 2 thread merge tasks were not copied"},
		"other other other account unlisted":                  {Severity: "private", Category: "a@example.test", Object: "/secret/path", Account: []byte(`"private"`), Message: "private"},
	} {
		if got := row.described(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	words := strings.Fields(migrationWords)
	if !slices.IsSorted(words) || slices.ContainsFunc(words, func(word string) bool { return !regexp.MustCompile(`^[A-Za-z0-9]{1,40}$`).MatchString(word) }) {
		t.Error("the list is not one of sorted, plain words")
	}
	for _, line := range strings.Split(strings.TrimSpace(migrationLosses), "\n") {
		if object, _, _ := strings.Cut(line, " "); !slices.Contains(words, strings.TrimSuffix(object, ":")) {
			t.Errorf("no word for %s", object)
		}
	}
	const private = `[{"severity":"warning","category":"dropped","object":"Email","account":7,"message":"ned@example.test lost /private/path"},{"severity":"warning","category":"dropped","object":"Email","account":7,"message":"another secret"},{"severity":"error","category":"failed","object":"ned@example.test","account":null,"message":"x"}]`
	const printed = "Not accepted: 1 error failed other global unlisted\nNot accepted: 2 warning dropped Email account unlisted\n"
	for file, content := range map[string]string{"": "", "fail-preview": "", "status-preview": `{}`, "during": "exit 1", "status-full": `{}`, "report-full": private} {
		f := migratable(t)
		var log strings.Builder
		f.migration.log = &log
		kind := "preview"
		if file == "during" || strings.HasSuffix(file, "full") {
			kind = "full"
		}
		f.put(t, "report-"+kind, private)
		if file != "" {
			f.put(t, file, cmp.Or(content, " "))
		}
		if _, err := migrateStore(context.Background(), f.migration); err == nil || log.String() != printed {
			t.Errorf("%q: %v printed %q", file, err, log.String())
		}
	}
}

func TestMigrationTellsWhichVolumeToKeep(t *testing.T) {
	const unmarked = "none"
	for _, tc := range []struct {
		name, step, marker string
		status             int
		arrange            func(*migrationFixture)
	}{
		{"the claim's content", "claim", storeGenerationUnfinished, 3, func(f *migrationFixture) {
			f.disk.mark = func(marker, generation string) (bool, error) {
				_, _ = writeStoreGeneration(marker, generation)
				return true, errConfiguration
			}
		}},
		{"the claim's directory", "claim", storeGenerationUnfinished, 3, func(f *migrationFixture) {
			f.disk.syncEntry = func(string) error { return errConfiguration }
		}},
		{"the new marker", "marker", storeGenerationUnfinished, 3, func(f *migrationFixture) {
			f.disk.mark = func(marker, generation string) (bool, error) {
				created, err := writeStoreGeneration(marker, generation)
				if strings.HasSuffix(marker, ".new") {
					err = errConfiguration
				}
				return created, err
			}
		}},
		{"the copied store", "marker", storeGenerationUnfinished, 3, func(f *migrationFixture) {
			f.disk.syncTree = func(string) error { return errConfiguration }
		}},
		{"the marker's directory", "marker", storeGenerationV1, 4, func(f *migrationFixture) {
			f.disk.syncEntry = func(dir string) error {
				if marker, _ := os.ReadFile(filepath.Join(dir, storeGenerationMarker)); string(marker) == storeGenerationV1 {
					return errConfiguration
				}
				return syncDirectory(dir)
			}
		}},
		{"nothing", unmarked, storeGenerationV1, 0, func(*migrationFixture) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := migratable(t)
			tc.arrange(&f)
			work := t.TempDir()
			t.Setenv("TMPDIR", work)
			var atMarker []string
			tree := f.disk.syncTree
			f.disk.syncTree = func(dir string) error {
				left, _ := os.ReadDir(work)
				for _, entry := range left {
					atMarker = append(atMarker, entry.Name())
				}
				return tree(dir)
			}
			claimed, err := migrateStore(context.Background(), f.migration)
			message, status := migrationResult(claimed, false, err)
			marker, _ := os.ReadFile(filepath.Join(f.target, storeGenerationMarker))
			if status != tc.status || string(marker) != tc.marker || (err == nil) != (tc.step == unmarked) || err != nil && err.Error() != tc.step {
				t.Fatalf("%d, marker %q: %s", status, marker, message)
			}
			if strings.Contains(message, "discard") != (tc.marker != storeGenerationV1) {
				t.Fatalf("a store with the marker %q ended with: %s", marker, message)
			}
			if len(atMarker) != 0 {
				t.Fatalf("the workspace was still there when the store was put on the disk: %q", atMarker)
			}
			if left, _ := os.ReadDir(work); len(left) != 0 {
				t.Fatal("the workspace was left behind")
			}
		})
	}
}

// The tree that is put on the disk is the whole target, except what root keeps there.
func TestMigrationSyncsTheWholeTree(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"data/deep", "lost+found", "data/lost+found"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("missing", filepath.Join(root, "data", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "lost+found"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "lost+found"), 0700) }) // #nosec G302 -- the fixture's own directory.
	file := filepath.Join(root, "data", "deep", "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := syncTree(root); err != nil {
		t.Fatalf("a tree could not be put on the disk: %v", err)
	}
	if err := os.Symlink(root, root+"-link"); err != nil || syncTree(root+"-link") == nil {
		t.Fatal("a link to a tree counts as on the disk")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	for _, path := range []string{file, filepath.Join(root, "data", "lost+found"), filepath.Join(root, "data", "deep")} {
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		if syncTree(root) == nil {
			t.Fatalf("a tree with an unreadable %s counts as on the disk", path)
		}
		if err := os.Chmod(path, 0700); err != nil { // #nosec G302 -- the fixture's own directory.
			t.Fatal(err)
		}
	}
}

// A marker that cannot be written is there all the same. The file size limit covers the whole
// process, and the test runner writes its own log file at any time, so a process of its own sets it.
func TestStoreGenerationTellsThatItCreatedTheMarker(t *testing.T) {
	if path := os.Getenv("STORE_GENERATION_MARKER"); path != "" {
		signal.Ignore(syscall.SIGXFSZ)
		var limit syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
			t.Fatal(err)
		}
		small := limit
		small.Cur = 0
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &small); err != nil {
			t.Fatal(err)
		}
		created, err := writeStoreGeneration(path, storeGenerationV1)
		// A coverage build writes its own files when this process ends.
		if restore := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); restore != nil {
			t.Fatal(restore)
		}
		if !created || err == nil {
			t.Fatalf("a marker without content counts as created = %v, error = %v", created, err)
		}
		if err := os.WriteFile(path+".refused", nil, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "marker")
	if created, err := writeStoreGeneration(path, storeGenerationV1); !created || err != nil {
		t.Fatal("a marker could not be created")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(executable, "-test.run=^TestStoreGenerationTellsThatItCreatedTheMarker$") // #nosec G204 -- this test binary.
	child.Env = append(os.Environ(), "STORE_GENERATION_MARKER="+path+".new")
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	// The child leaves this file: it did run this test.
	if _, err := os.Stat(path + ".new.refused"); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationPreviewKeepsItsPortReserved(t *testing.T) {
	f := migratable(t)
	address := strings.TrimPrefix(f.runtime.url, "http://")
	other, err := net.Listen("tcp", address)
	if err == nil {
		_ = other.Close()
		t.Fatal("another server took the migration preview port before startup")
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("check migration preview port: %v", err)
	}
	connection, err := net.DialTimeout("tcp", address, time.Second)
	if err == nil {
		_ = connection.Close()
		t.Fatal("the migration preview accepted a connection before startup")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("check migration preview readiness: %v", err)
	}
}
