// Command production-inputs answers one question about a queued change: could
// it alter what a production deploy does?
//
// The production inputs are declared in inputs.txt beside this file: one
// repository path per line, a directory ending in "/". Every production
// deploy runs from a working tree that holds only those paths (restrict), so a
// file outside the list cannot influence one, and a dependency the list misses
// fails that deploy instead of passing unnoticed. A queued change therefore
// alters production only when it changes a listed path (changed).
//
// Usage:
//
//	go run ./scripts/production-inputs changed --base <sha> --head <sha>
//	go run ./scripts/production-inputs restrict
//	go run ./scripts/production-inputs reachable
//
// changed prints one line, "production=true" or "production=false", and adds
// the reason to $GITHUB_STEP_SUMMARY. It answers true whenever it cannot
// decide: an unreadable commit, a list it cannot parse at either revision, or
// a failed comparison. A path counts when the list at the base or at the head
// covers it, so a change cannot take a file off the list and alter it in one
// step. The workflow step that calls it writes the job output itself and
// treats anything but an explicit "production=false" as true.
//
// restrict removes every tracked file the list does not cover from the working
// tree with git sparse-checkout, then verifies the result file by file. It
// refuses a list entry that matches nothing, and a symbolic link or a
// submodule under a listed path: either would let a path outside the list
// stand in for one inside it.
//
// reachable prints the tracked files a static trace reaches from the deploy
// action, and exits 1 when the list does not cover one of them. The trace is a
// second check, not the proof: it reads every branch of every script, which a
// single deploy does not exercise.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/devantler-tech/platform/internal/productioninputs"
)

// listPath is the declared list, relative to the repository root.
const listPath = productioninputs.Path

var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// git runs one git command in the repository and returns its standard output.
func git(repository string, arguments ...string) ([]byte, error) {
	command := exec.Command("git", append([]string{"-C", repository, "--no-replace-objects"}, arguments...)...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(arguments, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// splitNUL splits git's NUL-terminated output into its records.
func splitNUL(output []byte) []string {
	var records []string
	for _, record := range bytes.Split(output, []byte{0}) {
		if len(record) > 0 {
			records = append(records, string(record))
		}
	}
	return records
}

// listAt reads and parses the list as one commit holds it.
func listAt(repository, commit string) (productioninputs.List, error) {
	if _, err := git(repository, "cat-file", "-e", commit+":"+listPath); err != nil {
		return productioninputs.List{}, fmt.Errorf("commit %s has no %s", commit, listPath)
	}
	text, err := git(repository, "show", commit+":"+listPath)
	if err != nil {
		return productioninputs.List{}, err
	}
	return productioninputs.Parse(string(text))
}

// decision is the answer for one queued change and the evidence behind it.
type decision struct {
	production bool
	reason     string
	paths      []string
}

// decide compares two commits. Every failure answers production with the
// reason named, so no error can stand in for "nothing changed".
func decide(repository, base, head string) decision {
	deploy := func(format string, values ...any) decision {
		return decision{production: true, reason: fmt.Sprintf(format, values...)}
	}
	if !shaPattern.MatchString(base) || !shaPattern.MatchString(head) {
		return deploy("the base and head must be full commit ids")
	}
	for _, commit := range []string{base, head} {
		if _, err := git(repository, "cat-file", "-e", commit+"^{commit}"); err != nil {
			return deploy("commit %s cannot be read", commit)
		}
	}
	headList, err := listAt(repository, head)
	if err != nil {
		return deploy("the list at the head cannot be used: %v", err)
	}
	baseList, err := listAt(repository, base)
	if err != nil {
		return deploy("the list at the base cannot be used: %v", err)
	}
	output, err := git(repository, "diff", "--name-only", "-z", "--no-renames", base, head, "--")
	if err != nil {
		return deploy("the comparison failed: %v", err)
	}
	changed := splitNUL(output)
	if len(changed) == 0 {
		return deploy("the base and head hold the same files, which a queued change never does")
	}
	var touched []string
	for _, file := range changed {
		if baseList.Covers(file) || headList.Covers(file) {
			if file == productioninputs.CIWorkflow && productioninputs.OnlyPRManifestRegressionsChanged(base, head, func(args ...string) ([]byte, error) {
				return git(repository, args...)
			}) {
				continue
			}
			touched = append(touched, file)
		}
	}
	if len(touched) > 0 {
		return decision{production: true, reason: fmt.Sprintf("%d of %d changed files are production inputs", len(touched), len(changed)), paths: touched}
	}
	return decision{reason: fmt.Sprintf("none of the %d changed files requires a deploy", len(changed)), paths: changed}
}

// report explains the decision in the job summary, then prints the answer as
// the only line on standard output. The answer comes last, so a failure to
// write the explanation prints nothing and the caller falls back to true.
func report(result decision, stdout io.Writer) error {
	answer := fmt.Sprintf("production=%t", result.production)
	summary := fmt.Sprintf("- Production inputs: `%s` (%s).", answer, result.reason)
	for index, file := range result.paths {
		if index == 10 {
			summary += fmt.Sprintf("\n  - and %d more", len(result.paths)-index)
			break
		}
		summary += "\n  - `" + file + "`"
	}
	fmt.Fprintln(os.Stderr, summary)
	if target := os.Getenv("GITHUB_STEP_SUMMARY"); target != "" {
		file, err := os.OpenFile(target, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintln(file, summary); err != nil {
			_ = file.Close()
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(stdout, answer)
	return err
}

// tracked returns every file the checked-out commit tracks.
func tracked(repository string) ([]string, error) {
	output, err := git(repository, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	return splitNUL(output), nil
}

// links returns the tracked symbolic links and submodules the list covers.
func links(repository string, list productioninputs.List) ([]string, error) {
	output, err := git(repository, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var found []string
	for _, record := range splitNUL(output) {
		// "<mode> <object> <stage>\t<path>"
		fields, file, ok := strings.Cut(record, "\t")
		if !ok {
			return nil, fmt.Errorf("unexpected index record %q", record)
		}
		mode, _, _ := strings.Cut(fields, " ")
		if (mode == "120000" || mode == "160000") && list.Covers(file) {
			found = append(found, file)
		}
	}
	return found, nil
}

// staleEntries returns the list entries that match no tracked file.
func staleEntries(list productioninputs.List, files []string) []string {
	var stale []string
	for _, entry := range list.Entries() {
		matched := false
		for _, file := range files {
			if file == entry || (strings.HasSuffix(entry, "/") && strings.HasPrefix(file, entry)) {
				matched = true
				break
			}
		}
		if !matched {
			stale = append(stale, entry)
		}
	}
	return stale
}

// restrict leaves only the listed paths in the working tree and proves it.
func restrict(repository string, stdout io.Writer) error {
	text, err := os.ReadFile(filepath.Join(repository, filepath.FromSlash(listPath)))
	if err != nil {
		return err
	}
	list, err := productioninputs.Parse(string(text))
	if err != nil {
		return fmt.Errorf("%s: %w", listPath, err)
	}
	files, err := tracked(repository)
	if err != nil {
		return err
	}
	if stale := staleEntries(list, files); len(stale) > 0 {
		return fmt.Errorf("%s lists paths the repository does not track: %s", listPath, strings.Join(stale, ", "))
	}
	linked, err := links(repository, list)
	if err != nil {
		return err
	}
	if len(linked) > 0 {
		return fmt.Errorf("a production input may not be a symbolic link or a submodule: %s", strings.Join(linked, ", "))
	}

	// An anchored pattern per entry: "/k8s/" keeps that directory and nothing
	// named k8s deeper in the tree.
	var patterns strings.Builder
	for _, entry := range list.Entries() {
		patterns.WriteString("/" + entry + "\n")
	}
	command := exec.Command("git", "-C", repository, "sparse-checkout", "set", "--no-cone", "--stdin")
	command.Stdin = strings.NewReader(patterns.String())
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("git sparse-checkout: %w: %s", err, strings.TrimSpace(string(output)))
	}

	kept := 0
	for _, file := range files {
		_, statErr := os.Lstat(filepath.Join(repository, filepath.FromSlash(file)))
		present := statErr == nil
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		switch covered := list.Covers(file); {
		case covered && !present:
			return fmt.Errorf("production input %s is missing from the working tree", file)
		case !covered && present:
			return fmt.Errorf("%s is not a production input but is still in the working tree", file)
		case covered:
			kept++
		}
	}
	_, err = fmt.Fprintf(stdout, "The deploy working tree holds %d of %d tracked files: the declared production inputs.\n", kept, len(files))
	return err
}

func run(arguments []string, stdout io.Writer) int {
	if len(arguments) == 0 {
		fmt.Fprintln(os.Stderr, "usage: production-inputs changed --base <sha> --head <sha> | restrict | reachable")
		return 2
	}
	repository, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	switch arguments[0] {
	case "changed":
		flags := flag.NewFlagSet("changed", flag.ContinueOnError)
		base := flags.String("base", "", "commit the queued change is built on")
		head := flags.String("head", "", "commit that holds the queued change")
		if err := flags.Parse(arguments[1:]); err != nil || flags.NArg() != 0 {
			return 2
		}
		if err := report(decide(repository, *base, *head), stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		return 0
	case "restrict":
		if len(arguments) != 1 {
			return 2
		}
		if err := restrict(repository, stdout); err != nil {
			fmt.Fprintln(os.Stderr, "production-inputs:", err)
			return 1
		}
		return 0
	case "reachable":
		if len(arguments) != 1 {
			return 2
		}
		return reachable(repository, stdout)
	}
	fmt.Fprintf(os.Stderr, "unknown command %q\n", arguments[0])
	return 2
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout))
}
