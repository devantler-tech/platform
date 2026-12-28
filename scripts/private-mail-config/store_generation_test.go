package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A server that starts on the other generation's store damages it by opening it.
func TestStoreGenerationIsDecidedBeforeTheServerStarts(t *testing.T) {
	for _, tc := range []struct {
		name, version, marker, markerLink, storeLink string
		store, starts                                bool
		markerAfter                                  string
	}{
		{name: "0.16 on an empty volume", version: "0.16.27", starts: true},
		{name: "0.16 on its own store", version: "0.16.27", store: true, starts: true},
		{name: "the default on its own store", store: true, starts: true},
		{name: "0.16 on a marked store", version: "0.16.27", store: true, marker: "1\n", markerAfter: "1\n"},
		{name: "the default on a marked store", store: true, marker: "1\n", markerAfter: "1\n"},
		{name: "0.16 on a marked empty volume", version: "0.16.27", marker: "1\n", markerAfter: "1\n"},
		{name: "0.16 with an unknown marker", version: "0.16.27", store: true, marker: "0\n", markerAfter: "0\n"},
		{name: "0.16 with a dangling marker", version: "0.16.27", store: true, markerLink: "missing"},
		{name: "1.x on an empty volume", version: "1.2.1", starts: true, markerAfter: "1\n"},
		{name: "1.x on an unmarked store", version: "1.2.1", store: true},
		{name: "1.x on an unmarked linked store", version: "1.2.1", storeLink: "missing"},
		{name: "1.x on a marked store", version: "1.2.1", store: true, marker: "1\n", starts: true, markerAfter: "1\n"},
		{name: "1.3 on the store of 1.2", version: "1.3.2", store: true, marker: "1\n", starts: true, markerAfter: "1\n"},
		{name: "1.3 on an unmarked store", version: "1.3.2", store: true},
		{name: "1.x with an unknown marker", version: "1.2.1", store: true, marker: "2\n", markerAfter: "2\n"},
		{name: "1.x with an unfinished marker", version: "1.2.1", store: true, marker: "1", markerAfter: "1"},
		{name: "0.16 on an unfinished migration", version: "0.16.27", store: true, marker: storeGenerationUnfinished, markerAfter: storeGenerationUnfinished},
		{name: "1.x on an unfinished migration", version: "1.2.1", store: true, marker: storeGenerationUnfinished, markerAfter: storeGenerationUnfinished},
		{name: "1.x on a migration that has not begun", version: "1.2.1", marker: storeGenerationUnfinished, markerAfter: storeGenerationUnfinished},
		{name: "1.x with a linked marker", version: "1.2.1", store: true, markerLink: "elsewhere", markerAfter: "1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, started := runtimeFixture(t, matchedTools(t, tc.version))
			at := func(name string) string { return filepath.Join(r.dataDir, name) }
			steps := []error{os.WriteFile(at("elsewhere"), []byte(storeGenerationV1), 0600)}
			if tc.marker != "" {
				steps = append(steps, os.WriteFile(at(storeGenerationMarker), []byte(tc.marker), 0600))
			}
			if tc.markerLink != "" {
				steps = append(steps, os.Symlink(at(tc.markerLink), at(storeGenerationMarker)))
			}
			if tc.store {
				steps = append(steps, os.Mkdir(at("data"), 0700))
			}
			if tc.storeLink != "" {
				steps = append(steps, os.Symlink(at(tc.storeLink), at("data")))
			}
			for _, err := range steps {
				if err != nil {
					t.Fatal(err)
				}
			}
			if startsServer(t, inputsFor(t, tc.version), r, started) != tc.starts {
				t.Fatalf("server started = %v, want %v", !tc.starts, tc.starts)
			}
			after, err := os.ReadFile(at(storeGenerationMarker))
			if tc.markerAfter == "" && !os.IsNotExist(err) || tc.markerAfter != "" && string(after) != tc.markerAfter {
				t.Fatalf("marker is %q, want %q", after, tc.markerAfter)
			}
		})
	}
}

// A setup that does not hold the volume leaves it as it is.
func TestStoreGenerationIsDecidedUnderTheVolumeLock(t *testing.T) {
	r, started := runtimeFixture(t, matchedTools(t, "1.2.1"))
	lock, err := os.OpenFile(filepath.Join(r.dataDir, ".private-mail-bootstrap.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	dir := inputsFor(t, "1.2.1")
	for _, held := range []bool{true, false} {
		operation := syscall.LOCK_UN
		if held {
			operation = syscall.LOCK_EX | syscall.LOCK_NB
		}
		if err := syscall.Flock(int(lock.Fd()), operation); err != nil {
			t.Fatal(err)
		}
		if startsServer(t, dir, r, started) == held {
			t.Fatalf("lock held elsewhere = %v, and the server started = %v", held, held)
		}
		if _, err := os.Lstat(filepath.Join(r.dataDir, storeGenerationMarker)); os.IsNotExist(err) != held {
			t.Fatalf("lock held elsewhere = %v, and the marker is there = %v", held, held)
		}
	}
}

// A volume that cannot be read is not an unmarked one, and a marker is never replaced.
func TestStoreGenerationRefusesWhatItCannotReadOrWrite(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"0.16.27", "1.2.1", "1.3.2"} {
		profile, err := schemaFor(version)
		if err != nil {
			t.Fatal(err)
		}
		if verifyStoreGeneration(file, profile) == nil {
			t.Fatalf("%s accepted a volume that cannot be read", version)
		}
	}
	if created, err := writeStoreGeneration(file, storeGenerationV1); created || err == nil {
		t.Fatal("a file in the marker's place was replaced")
	}
}
