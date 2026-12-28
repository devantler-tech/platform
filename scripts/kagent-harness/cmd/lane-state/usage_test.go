package main

import (
	"path/filepath"
	"strings"
	"testing"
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
