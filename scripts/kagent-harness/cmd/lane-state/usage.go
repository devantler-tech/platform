package main

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// procFolder is where the sandbox's kernel tells about its memory.
var procFolder = "/proc"

// memoryUse is what the sandbox's memory holds: programs, or files and the rest. The
// files a run leaves in its sandbox count against the sandbox's memory limit too
// (devantler-tech/platform#8900).
type memoryUse struct {
	at             time.Time
	used, programs int64 // KiB
	largest        []string
}

// memoryInUse is how many KiB are in use now, or -1 where the kernel does not tell.
func memoryInUse() int64 {
	total, free := statusValue(filepath.Join(procFolder, "meminfo"), "MemTotal"), statusValue(filepath.Join(procFolder, "meminfo"), "MemFree")
	if total <= 0 || free < 0 || free > total {
		return -1
	}
	return total - free
}

// readMemory reads the memory in use now. It is nil where the kernel does not tell.
func readMemory() *memoryUse {
	use := &memoryUse{at: time.Now().UTC(), used: memoryInUse()}
	if use.used < 0 {
		return nil
	}
	byName := map[string]int64{}
	folders, _ := filepath.Glob(filepath.Join(procFolder, "[0-9]*"))
	for _, folder := range folders {
		resident := statusValue(filepath.Join(folder, "status"), "VmRSS")
		name, err := os.ReadFile(filepath.Join(folder, "comm"))
		if resident <= 0 || err != nil {
			continue
		}
		use.programs += resident
		byName[strings.TrimSpace(string(name))] += resident
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(byName[b], byName[a]), cmp.Compare(a, b))
	})
	for _, name := range names[:min(3, len(names))] {
		use.largest = append(use.largest, fmt.Sprintf("%q %d MiB", name, byName[name]>>10))
	}
	return use
}

// statusValue is a "Name:  123 kB" line's number, or -1.
func statusValue(file, name string) int64 {
	data, err := os.ReadFile(file)
	if err != nil {
		return -1
	}
	for line := range strings.Lines(string(data)) {
		if rest, ok := strings.CutPrefix(line, name+":"); ok {
			value, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
			if err != nil {
				return -1
			}
			return value
		}
	}
	return -1
}

func (m *memoryUse) fact(name string) string {
	return fmt.Sprintf("%s: %d MiB in use at %s, %d MiB of it programs (%s)", name, m.used>>10,
		m.at.Format("15:04:05Z"), m.programs>>10, strings.Join(m.largest, ", "))
}
