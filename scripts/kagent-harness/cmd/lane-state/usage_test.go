package main

import (
	"context"
	"crypto/sha256"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTheMemoryIsSplitIntoProgramsAndTheRest(t *testing.T) {
	previous := procFolder
	procFolder = t.TempDir()
	t.Cleanup(func() { procFolder = previous })
	if use := readMemory(); use != nil {
		t.Fatalf("read a memory nobody told of: %+v", use)
	}
	writeTestFile(t, filepath.Join(procFolder, "meminfo"), "MemTotal:        4194304 kB\nMemFree:         1048576 kB\n")
	for id, process := range map[string][2]string{
		"1": {"claude", "1048576"}, "7": {"node", "51200"}, "8": {"node", "51200"}, "9": {"sh", "1024"}, "10": {"git", "2048"},
	} {
		writeTestFile(t, filepath.Join(procFolder, id, "comm"), process[0]+"\n")
		writeTestFile(t, filepath.Join(procFolder, id, "status"), "Name:\t"+process[0]+"\nVmRSS:\t "+process[1]+" kB\n")
	}
	writeTestFile(t, filepath.Join(procFolder, "11", "comm"), "gone\n") // It ended while it was read.
	fact := readMemory().fact("Memory now")
	if !strings.HasPrefix(fact, "Memory now: 3072 MiB in use at ") ||
		!strings.HasSuffix(fact, `, 1127 MiB of it programs ("claude" 1024 MiB, "node" 100 MiB, "git" 2 MiB)`) {
		t.Fatal(fact)
	}
}

// A test or a build is often over before the next report, and its peak is what counts
// against the sandbox's limit.
func TestAPeakBetweenTwoReportsIsNoticed(t *testing.T) {
	previousFolder, previousEvery := procFolder, memoryEvery
	procFolder, memoryEvery = t.TempDir(), time.Millisecond
	t.Cleanup(func() { procFolder, memoryEvery = previousFolder, previousEvery })
	inUse := func(free string) {
		writeTestFile(t, filepath.Join(procFolder, "meminfo"), "MemTotal:        4194304 kB\nMemFree:         "+free+" kB\n")
	}

	var most mostUse
	for _, look := range []struct {
		free string
		want int64
	}{{"3145728", 1 << 20}, {"1048576", 3 << 20}, {"4000000", 3 << 20}, {"0", 4 << 20}} {
		inUse(look.free)
		most.lookAtMemory()
		if most.memory.used != look.want {
			t.Fatalf("with %s kB free the most is %d KiB, not %d", look.free, most.memory.used, look.want)
		}
	}

	// The run ends long before its first report.
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	kept := (&checkpoint{}).keep(ctx, t.TempDir(), [sha256.Size]byte{}, runRecord{}, io.Discard)
	if kept.memory == nil || kept.memory.used != 4<<20 {
		t.Fatalf("the run's peak was missed: %+v", kept.memory)
	}
}
