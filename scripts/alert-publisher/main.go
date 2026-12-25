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
	if *initialize {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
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
	refusedInput := false
	switch {
	case *drain:
	case *observationDir != "":
		// A refused slot never holds back the other routes or persisted work:
		// the run records the rest, drains, and still fails at the end.
		values, refused, err := readObservationDir(*observationDir)
		if err != nil {
			_, _ = fmt.Fprintln(output, "Observation directory was refused; no observation is recorded.")
		}
		for _, name := range refused {
			_, _ = fmt.Fprintln(output, "Observation slot was refused: "+name)
		}
		refusedInput = err != nil || len(refused) > 0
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
	// The run bounds its setup and its publication separately.
	err = p.runAll(context.Background(), events)
	if refusedInput && !errors.Is(err, errInput) {
		err = errors.Join(err, errInput)
	}
	if err != nil {
		if errors.Is(err, errQuarantined) {
			return report(4, err)
		}
		if errors.Is(err, errStore) || errors.Is(err, errFull) || errors.Is(err, errInput) {
			return report(2, err)
		}
		if errors.As(err, new(*heldError)) {
			return report(0, err)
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
// observation per route, each in a regular file named <route>.json. Any other
// entry refuses only its own slot, which is named without its contents. A
// directory that cannot be read safely, or that holds more entries than a run
// needs, refuses every slot. An empty directory only processes persisted work.
func readObservationDir(dir string) ([]observation, []string, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return nil, nil, errInput
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > maxObservations {
		return nil, nil, errInput
	}
	var events []observation
	var refused []string
	for _, entry := range entries {
		name := entry.Name()
		route, ok := strings.CutSuffix(name, ".json")
		if _, known := routes[route]; !ok || !known || !entry.Type().IsRegular() {
			refused = append(refused, slotName(name))
			continue
		}
		// The file name and the observation agree on the route, so no two
		// slots can carry one route.
		value, err := readObservation(nil, filepath.Join(dir, name))
		if err != nil || value.Route != route {
			refused = append(refused, slotName(name))
			continue
		}
		events = append(events, value)
	}
	return events, refused, nil
}

// slotName shows a refused entry's name only when it is short and plain, so a
// log line can never carry control characters or arbitrary text.
func slotName(name string) string {
	if len(name) <= 80 && strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") == "" {
		return name
	}
	return "an entry with an unprintable name"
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
