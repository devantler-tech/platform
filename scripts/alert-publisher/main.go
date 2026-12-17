// alert-publisher is deliberately not wired to a deployment or existing route.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type remoteFactory func(string) (githubAPI, error)
type r2Factory func(r2Settings, r2Credentials) (*r2JournalStore, error)

func command(args []string, input io.Reader, output io.Writer, factory remoteFactory) int {
	return commandWithJournal(args, input, output, factory, newR2JournalStore)
}

func commandWithJournal(args []string, input io.Reader, output io.Writer, factory remoteFactory, makeStore r2Factory) int {
	report := func(code int, message any) int {
		if _, err := fmt.Fprintln(output, message); err != nil && code == 0 {
			return 2
		}
		return code
	}
	flags := flag.NewFlagSet("alert-publisher", flag.ContinueOnError)
	// Flag parse failures can echo untrusted argument values. Emit fixed errors.
	flags.SetOutput(io.Discard)
	enabled := flags.Bool("enabled", false, "enable the prepared publisher")
	drain := flags.Bool("drain", false, "process pending journal entries only")
	observationPath := flags.String("observation-file", "", "read one observation from an absolute file path")
	observationDir := flags.String("observation-dir", "", "read one observation per route from an absolute directory")
	dir := flags.String("state-dir", "", "private durable state directory")
	backend := flags.String("journal-backend", "local", "explicit journal backend")
	r2Config := flags.String("r2-config-file", "", "private R2 journal configuration file")
	r2Credential := flags.String("r2-credential-file", "", "projected R2 credential file")
	initialize := flags.Bool("initialize-journal", false, "create an absent remote journal once")
	tokenPath := flags.String("token-file", "", "projected GitHub broker installation token")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return report(2, "Invalid publisher invocation.")
	}
	if !*enabled {
		return report(0, "Publisher is disabled.")
	}
	if *observationPath != "" && (*drain || *initialize || !filepath.IsAbs(*observationPath)) {
		return report(2, "Publisher deployment facts are incomplete.")
	}
	if *observationDir != "" && (*drain || *initialize || *observationPath != "" || !filepath.IsAbs(*observationDir)) {
		return report(2, "Publisher deployment facts are incomplete.")
	}
	switch *backend {
	case "local":
		if !filepath.IsAbs(*dir) || *r2Config != "" || *r2Credential != "" || *initialize {
			return report(2, "Publisher deployment facts are incomplete.")
		}
	case "r2":
		if *dir != "" || !filepath.IsAbs(*r2Config) || !filepath.IsAbs(*r2Credential) {
			return report(2, "Publisher deployment facts are incomplete.")
		}
	default:
		return report(2, "Publisher deployment facts are incomplete.")
	}
	if *initialize && (*drain || *tokenPath != "") {
		return report(2, "Publisher deployment facts are incomplete.")
	}
	if !*initialize && !filepath.IsAbs(*tokenPath) {
		return report(2, "Publisher deployment facts are incomplete.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if *initialize {
		facts, credential, err := loadR2Facts(*r2Config, *r2Credential)
		if err != nil {
			return report(2, "Publisher storage configuration is unavailable or invalid.")
		}
		store, err := makeStore(facts, credential)
		if err != nil || store.Initialize(ctx) != nil {
			return report(2, "Remote journal initialization was not confirmed.")
		}
		return report(0, "Remote journal was initialized and read back.")
	}
	var events []observation
	switch {
	case *drain:
	case *observationDir != "":
		values, err := readObservationDir(*observationDir)
		if err != nil {
			return report(2, errInput)
		}
		events = values
	default:
		value, err := readObservation(input, *observationPath)
		if err != nil {
			return report(2, errInput)
		}
		events = []observation{value}
	}
	var store journalStore
	if *backend == "r2" {
		facts, credential, err := loadR2Facts(*r2Config, *r2Credential)
		if err != nil {
			return report(2, "Publisher storage configuration is unavailable or invalid.")
		}
		store, err = makeStore(facts, credential)
		if err != nil {
			return report(2, "Publisher storage configuration is unavailable or invalid.")
		}
	}
	token, err := loadPublisherToken(*tokenPath)
	if err != nil {
		return report(2, "Publisher credential is unavailable.")
	}
	api, err := factory(token)
	if err != nil {
		return report(2, "Publisher App identity is unverified.")
	}
	p := publisher{dir: *dir, api: api, now: time.Now, store: store}
	if err = p.runAll(ctx, events); err != nil {
		if errors.Is(err, errQuarantined) {
			return report(4, err)
		}
		if errors.Is(err, errStore) || errors.Is(err, errFull) || errors.Is(err, errInput) {
			return report(2, err)
		}
		return report(3, err)
	}
	return report(0, "Observation processed; confirmed receipts are recorded in the journal.")
}

func readObservation(input io.Reader, path string) (observation, error) {
	if path == "" {
		return decodeObservation(input)
	}
	// The init container writes a regular file before the publisher starts.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return observation{}, errInput
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return observation{}, errInput
	}
	return decodeObservation(file)
}

// readObservationDir reads the directory init containers fill with one
// observation per route. Every entry must be a regular *.json file; anything
// else refuses the whole set rather than being skipped. An empty directory is
// valid and only processes persisted work.
func readObservationDir(dir string) ([]observation, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return nil, errInput
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > maxObservations {
		return nil, errInput
	}
	events := make([]observation, 0, len(entries))
	seen := map[string]bool{}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") {
			return nil, errInput
		}
		value, err := readObservation(nil, filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, errInput
		}
		// Two observations of one route could disagree; refuse both.
		if seen[value.Route] {
			return nil, errInput
		}
		seen[value.Route] = true
		events = append(events, value)
	}
	return events, nil
}

func loadPublisherToken(path string) (string, error) {
	// Kubernetes projects Secrets through symlinks. Check the opened target,
	// and never wait for a token written through a FIFO.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", errQuarantined
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0027 != 0 {
		return "", errQuarantined
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxTokenBytes+2))
	token := strings.TrimSuffix(string(raw), "\n")
	if err != nil || !validInstallationToken(token) {
		return "", errQuarantined
	}
	return token, nil
}
func main() {
	os.Exit(command(os.Args[1:], os.Stdin, os.Stderr, func(token string) (githubAPI, error) { return newGitHubRemote(token, nil) }))
}
