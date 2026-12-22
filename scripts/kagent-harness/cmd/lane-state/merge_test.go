package main

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func sourceFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	source := t.TempDir()
	for name, content := range files {
		target := filepath.Join(source, name)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return source
}

func snapshotFixture(t *testing.T, files map[string]string) map[string]stateEntry {
	t.Helper()
	source := sourceFixture(t, files)
	// Use the current harness's exact archive writer and verifier.
	archive := filepath.Join(t.TempDir(), "notes.tar")
	if _, err := writeArchive(source, archive); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	file, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(restoreArchive(directory, file), file.Close()); err != nil {
		t.Fatal(err)
	}
	entries, err := snapshot(directory)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestReconcileConcurrentSnapshots(t *testing.T) {
	tests := []struct {
		name        string
		base        map[string]string
		proposed    map[string]string
		latest      map[string]string
		want        []stateChange
		conflicting bool
	}{
		{
			name:     "updates different notes",
			base:     map[string]string{"review.md": "original", "operations.md": "original"},
			proposed: map[string]string{"review.md": "mine", "operations.md": "original"},
			latest:   map[string]string{"review.md": "original", "operations.md": "theirs"},
			want:     []stateChange{{path: "review.md"}},
		},
		{
			name:     "simultaneous new directory children",
			proposed: map[string]string{"notes/review.md": "mine"},
			latest:   map[string]string{"notes/operations.md": "theirs"},
			want:     []stateChange{{path: "notes/review.md"}},
		},
		{
			name:     "replayed identical update",
			base:     map[string]string{"review.md": "original"},
			proposed: map[string]string{"review.md": "same"},
			latest:   map[string]string{"review.md": "same"},
		},
		{
			name:     "unchanged stale snapshot",
			base:     map[string]string{"review.md": "original"},
			proposed: map[string]string{"review.md": "original"},
			latest:   map[string]string{"review.md": "theirs", "operations.md": "new"},
		},
		{
			name:   "deletion preserves unrelated new note",
			base:   map[string]string{"review.md": "original"},
			latest: map[string]string{"review.md": "original", "operations.md": "new"},
			want:   []stateChange{{path: "review.md", remove: true}},
		},
		{
			name:        "same note rewritten",
			base:        map[string]string{"review.md": "original"},
			proposed:    map[string]string{"review.md": "mine"},
			latest:      map[string]string{"review.md": "theirs"},
			conflicting: true,
		},
		{
			name:        "delete versus update",
			base:        map[string]string{"review.md": "original"},
			latest:      map[string]string{"review.md": "theirs"},
			conflicting: true,
		},
		{
			name:        "delete directory versus add note",
			base:        map[string]string{"notes/review.md": "original"},
			latest:      map[string]string{"notes/review.md": "original", "notes/operations.md": "new"},
			conflicting: true,
		},
		{
			name:        "replace directory with file versus add note",
			base:        map[string]string{"notes/review.md": "original"},
			proposed:    map[string]string{"notes": "mine"},
			latest:      map[string]string{"notes/review.md": "original", "notes/operations.md": "new"},
			conflicting: true,
		},
	}
	for _, trial := range tests {
		t.Run(trial.name, func(t *testing.T) {
			baseline := snapshotFixture(t, trial.base)
			proposed := snapshotFixture(t, trial.proposed)
			latest := snapshotFixture(t, trial.latest)
			before := maps.Clone(latest)
			changes, err := reconcileState(baseline, proposed, latest)
			if (err != nil) != trial.conflicting || !reflect.DeepEqual(changes, trial.want) {
				t.Fatalf("got %v, %v; want %v, conflict %t", changes, err, trial.want, trial.conflicting)
			}
			if !maps.Equal(latest, before) {
				t.Fatal("planning mutated the current private state")
			}
		})
	}
}

func TestReconciledArchiveRetainsBothTurns(t *testing.T) {
	baseline := sourceFixture(t, map[string]string{"notes/review.md": "before", "notes/operations.md": "before"})
	proposed := sourceFixture(t, map[string]string{"notes/review.md": "ours", "notes/operations.md": "before"})
	latest := sourceFixture(t, map[string]string{"notes/review.md": "before", "notes/operations.md": "theirs"})
	output := filepath.Join(t.TempDir(), "notes.tar")
	if err := writeReconciledArchive(baseline, proposed, latest, output); err != nil {
		t.Fatal(err)
	}
	restored := t.TempDir()
	f, err := os.Open(output)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(restoreArchive(restored, f), f.Close()); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"notes/review.md": "ours", "notes/operations.md": "theirs"} {
		got, err := os.ReadFile(filepath.Join(restored, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v; want %q", name, got, err, want)
		}
	}

	conflict := sourceFixture(t, map[string]string{"notes/review.md": "another edit"})
	refused := filepath.Join(t.TempDir(), "not-created.tar")
	if err := writeReconciledArchive(baseline, proposed, conflict, refused); err == nil {
		t.Fatal("expected conflicting file edits to refuse the save")
	}
	if _, err := os.Stat(refused); !os.IsNotExist(err) {
		t.Fatalf("conflicting write created a candidate: %v", err)
	}
}
