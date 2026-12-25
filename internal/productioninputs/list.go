// Package productioninputs reads the list of production inputs: the paths a
// production deploy can read. The classifier that decides whether a queued
// change deploys and the observer that decides whether production is behind
// main use this one reader, so they cannot disagree about the list.
package productioninputs

import (
	"bufio"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
)

// Path is the declared list, relative to the repository root.
const Path = "scripts/production-inputs/inputs.txt"

// List is a parsed list: directories keep their trailing slash.
type List struct {
	dirs  []string
	files map[string]bool
}

// Parse reads the list format. It refuses anything that is not a plain
// repository-relative path, because the same lines become sparse-checkout
// patterns, where a wildcard or a negation would mean something else.
func Parse(text string) (List, error) {
	list := List{files: map[string]bool{}}
	seen := map[string]bool{}
	scanner := bufio.NewScanner(strings.NewReader(text))
	for number := 1; scanner.Scan(); number++ {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line != strings.TrimSpace(line) {
			return List{}, fmt.Errorf("line %d: surrounding whitespace", number)
		}
		if strings.ContainsAny(line, "*?[]!\\\"' \t") {
			return List{}, fmt.Errorf("line %d: %q is not a plain path", number, line)
		}
		directory := strings.HasSuffix(line, "/")
		clean := path.Clean(line)
		if directory {
			clean += "/"
		}
		if clean != line || strings.HasPrefix(line, "/") || strings.HasPrefix(line, "../") || line == "../" || line == "./" {
			return List{}, fmt.Errorf("line %d: %q is not a normalized repository path", number, line)
		}
		if seen[line] {
			return List{}, fmt.Errorf("line %d: %q is listed twice", number, line)
		}
		seen[line] = true
		if directory {
			list.dirs = append(list.dirs, line)
		} else {
			list.files[line] = true
		}
	}
	if err := scanner.Err(); err != nil {
		return List{}, err
	}
	if len(seen) == 0 {
		return List{}, errors.New("the list is empty")
	}
	sort.Strings(list.dirs)
	return list, nil
}

// Covers reports whether the list holds the path.
func (list List) Covers(file string) bool {
	if list.files[file] {
		return true
	}
	for _, directory := range list.dirs {
		if strings.HasPrefix(file, directory) {
			return true
		}
	}
	return false
}

// Entries returns every list entry, sorted.
func (list List) Entries() []string {
	all := append([]string{}, list.dirs...)
	for file := range list.files {
		all = append(all, file)
	}
	sort.Strings(all)
	return all
}
