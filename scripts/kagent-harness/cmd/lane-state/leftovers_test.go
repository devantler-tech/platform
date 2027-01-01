package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func useDataFolder(t *testing.T) string {
	t.Helper()
	previous := dataFolder
	dataFolder = t.TempDir()
	t.Cleanup(func() { dataFolder = previous })
	return dataFolder
}

func namesIn(t *testing.T, folder string) []string {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestARunClearsWhatItAddedBesideItsCheckout(t *testing.T) {
	recording(t)
	claudeHome(t)
	folder := useDataFolder(t)
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "kept"), "kept\n")
	for _, name := range []string{"kagent", "earlier"} {
		if err := os.Mkdir(filepath.Join(folder, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Go's module cache has no write permission. A link is no folder of the run's own.
	script := `cd "` + folder + `"; mkdir -p workspace/monorepo claude codex .config w/clone go/pkg/mod/module .cache/go-build .npm; ` +
		`printf x >go/pkg/mod/module/file; chmod 0500 go/pkg/mod/module go/pkg/mod; printf x >notes.txt; ln -s "` + outside + `" link; `
	store := newTestStore(t)
	var output, notice bytes.Buffer
	if err := run(t.Context(), store.url, []string{"sh", "-ec", script + claudeTurn("success")}, nil, &output, &notice); err != nil {
		t.Fatal(err)
	}
	want := []string{".config", "claude", "codex", "earlier", "kagent", "link", "notes.txt", "workspace"}
	if got := namesIn(t, folder); !slices.Equal(got, want) {
		t.Fatalf("the run left %q, want %q (%s)", got, want, &notice)
	}
	if got := namesIn(t, filepath.Join(folder, "workspace")); !slices.Equal(got, []string{"monorepo"}) {
		t.Fatalf("the checkout is gone: %q", got)
	}
	if got := namesIn(t, outside); !slices.Equal(got, []string{"kept"}) {
		t.Fatalf("the run followed a link: %q", got)
	}
	if !strings.Contains(output.String(), `"success"`) || strings.Contains(notice.String(), "leftovers") {
		t.Fatalf("output=%q notice=%q", &output, &notice)
	}
	_, report := store.recordFile(t, runsFolder+today()+"/report-")
	if !strings.Contains(report, "- Most disk: ") || !strings.Contains(report, " GB in use on the file system of "+folder+" at ") {
		t.Fatalf("the report does not say how much the run kept:\n%s", report)
	}
}

// The sandbox keeps /tmp in the run's memory, so both harnesses send tools to the disk.
func TestTemporaryFilesLieInTheWorkFolderAndAreCleared(t *testing.T) {
	const useScratch = `file="$(mktemp "$TMPDIR/tool.XXXXXX")"; printf '%s' "$file" >"$TEST_SCRATCH"; `
	t.Setenv("TMPDIR", t.TempDir()) // A value from outside does not win.
	for _, turn := range []struct {
		name  string
		args  []string
		input string
	}{
		{"claude", []string{"sh", "-ec", useScratch + claudeTurn("success")}, ""},
		{"codex", []string{"--codex-stdio", "sh", "-ec", useScratch + emitNativeCompletion}, nativeStart},
	} {
		t.Run(turn.name, func(t *testing.T) {
			recording(t)
			claudeHome(t)
			folder := useDataFolder(t)
			t.Setenv("LANE_CODEX_CHECKOUT", t.TempDir())
			// An interrupted turn is not cleared, so the next one finds its files.
			if err := os.MkdirAll(filepath.Join(folder, "work", "tmp", "clone"), 0700); err != nil {
				t.Fatal(err)
			}
			told := filepath.Join(t.TempDir(), "file")
			t.Setenv("TEST_SCRATCH", told)
			var notice bytes.Buffer
			if err := run(t.Context(), newTestStore(t).url, turn.args, strings.NewReader(turn.input), io.Discard, &notice); err != nil {
				t.Fatalf("%v (%s)", err, &notice)
			}
			file, err := os.ReadFile(told)
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(folder, "work", "tmp"); filepath.Dir(string(file)) != want {
				t.Fatalf("a temporary file was made as %q, not in %q", file, want)
			}
			if got := namesIn(t, folder); len(got) != 0 {
				t.Fatalf("the run left %q", got)
			}
		})
	}
}

func TestWithoutAWorkFolderTemporaryFilesStayWhereTheyWere(t *testing.T) {
	dataFolder = filepath.Join(useDataFolder(t), "missing")
	if got := scratchFolder(); got != nil {
		t.Fatalf("tools were sent to %q", got)
	}
}

func TestAFailedTurnIsClearedToo(t *testing.T) {
	folder := useDataFolder(t)
	store := newTestStore(t)
	script := `mkdir -p "` + folder + `/w/clone"; exit 1`
	if err := run(t.Context(), store.url, []string{"sh", "-ec", script}, nil, io.Discard, io.Discard); err == nil {
		t.Fatal("a failed turn reported success")
	}
	if got := namesIn(t, folder); len(got) != 0 {
		t.Fatalf("the failed turn left %q", got)
	}
}

// The turn is saved by then, so what cannot be removed in time never fails the run.
func TestASlowClearUpDoesNotFailTheRun(t *testing.T) {
	folder := useDataFolder(t)
	previous := clearTime
	clearTime = 0
	t.Cleanup(func() { clearTime = previous })
	before := folderNames()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.MkdirAll(filepath.Join(folder, name, "clone"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now()
	clearLeftovers(before, io.Discard)
	if waited := time.Since(started); waited > 5*time.Second {
		t.Fatalf("the run waited %s", waited)
	}
}

func TestWithoutAWorkFolderNothingIsRemovedOrTold(t *testing.T) {
	folder := useDataFolder(t)
	dataFolder = filepath.Join(folder, "missing")
	var notice bytes.Buffer
	clearLeftovers(folderNames(), &notice)
	if use := readFiles(); use != nil || notice.Len() != 0 {
		t.Fatalf("use=%+v notice=%q", use, &notice)
	}
}

func TestTheLargestLookIsKept(t *testing.T) {
	useDataFolder(t)
	most := mostUse{files: &fileUse{at: time.Date(2026, 12, 28, 17, 30, 0, 0, time.UTC), used: 1 << 62}}
	most.lookAtFiles()
	if got := most.facts(); len(got) != 1 || !strings.HasSuffix(got[0], " at 17:30:00Z") || !strings.HasPrefix(got[0], "Most disk: ") {
		t.Fatalf("facts %q", got)
	}
}
