package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Each Claude Code or Codex run leaves its record in its role's store, beside
// the role's memory: its transcript, its subagents' transcripts and a short
// report, under runs/<UTC date>/, named after the time the run took the role's
// memory (transcript-<HHMMSS>.jsonl, transcript-<HHMMSS>/agent-<id>.jsonl and
// report-<HHMMSS>.md). The Agent Improver reads them through the store's
// read-only reader (devantler-tech/monorepo#5335), which serves runs/ and
// nothing else. A run that cannot leave its record does not report success.
//
// The runs of one role take its memory one at a time, so no two of them name
// a record after the same second. The report is written last: a report means
// the record is whole.
const (
	runsFolder = "/runs/"
	// The store keeps a role's records for this many days by their UTC date. Its
	// memory shares the volume, and a full volume would stop every save.
	runRetentionDays = 14
	// The report keeps at most this much of the run's final message.
	maxFinalMessage = 64 << 10
	// A run of a Codex root thread spawns its subagents as threads of their own.
	maxChildThreads = 64
)

// recordRuns is on in the image (main). The tests that check what a run
// records turn it on; the others leave the store's runs/ alone.
var recordRuns = false

// The record is saved even after the run was cancelled, within this time.
var recordTime = 2 * time.Minute

const (
	harnessClaude = "claude-code"
	harnessCodex  = "codex"
)

// runRecord is what a turn tells about itself for its record. A turn that
// leaves no Harness, such as a session of kagent's native harness, records
// nothing.
type runRecord struct {
	Harness string
	// Session is the Claude Code session or the Codex root thread.
	Session string
	// Children are the Codex threads other than the root the run's stream named.
	Children []string
	// Final is the run's last message: the report its role asks it to end with.
	Final string
	// Facts are further report lines the harness gave, each "Name: value".
	Facts []string

	started, ended time.Time
	outcome        string
}

var uuidShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// subagentName is the reader's name for a subagent transcript.
var subagentName = regexp.MustCompile(`^agent-[0-9a-f]+\.jsonl$`)

func (r *runRecord) addChild(thread string) {
	if thread == "" || thread == r.Session || slices.Contains(r.Children, thread) || len(r.Children) >= maxChildThreads {
		return
	}
	r.Children = append(r.Children, thread)
}

// transcriptFile is one transcript to upload: where the run left it, and the
// name it gets in the store.
type transcriptFile struct{ path, name string }

// locate finds the run's transcript and its subagents' transcripts. What it
// cannot find goes into the report instead.
func (r *runRecord) locate() (main string, subagents []transcriptFile, problems []string) {
	if !uuidShape.MatchString(r.Session) {
		return "", nil, []string{"The run's stream named no session, so its transcript was not found."}
	}
	switch r.Harness {
	case harnessClaude:
		home := configHome("CLAUDE_CONFIG_DIR", ".claude")
		matches, _ := filepath.Glob(filepath.Join(home, "projects", "*", r.Session+".jsonl"))
		if len(matches) != 1 {
			return "", nil, []string{fmt.Sprintf("Claude Code's transcript of session %s was found %d times, not once.", r.Session, len(matches))}
		}
		main = matches[0]
		// Claude Code keeps a session's subagents beside it, one file each, already
		// named as the reader expects.
		found, _ := filepath.Glob(filepath.Join(filepath.Dir(main), r.Session, "subagents", "*.jsonl"))
		for _, file := range found {
			if name := filepath.Base(file); subagentName.MatchString(name) {
				subagents = append(subagents, transcriptFile{file, name})
			} else {
				problems = append(problems, "A subagent transcript with an unexpected name was left out.")
			}
		}
	case harnessCodex:
		sessions := filepath.Join(configHome("CODEX_HOME", ".codex"), "sessions")
		main, problems = codexRollout(sessions, r.Session)
		for _, child := range r.Children {
			if !uuidShape.MatchString(child) {
				problems = append(problems, "A subagent thread with an unexpected id was left out.")
				continue
			}
			file, missing := codexRollout(sessions, child)
			problems = append(problems, missing...)
			if file != "" {
				name := "agent-" + strings.ToLower(strings.ReplaceAll(child, "-", "")) + ".jsonl"
				subagents = append(subagents, transcriptFile{file, name})
			}
		}
	}
	return main, subagents, problems
}

func configHome(variable, folder string) string {
	if home := os.Getenv(variable); filepath.IsAbs(home) {
		return home
	}
	return filepath.Join(os.Getenv("HOME"), folder)
}

// codexRollout finds the rollout file Codex keeps for a thread, named
// rollout-<time>-<thread>.jsonl under sessions/<year>/<month>/<day>/.
func codexRollout(sessions, thread string) (string, []string) {
	var found []string
	suffix := "-" + thread + ".jsonl"
	_ = filepath.WalkDir(sessions, func(file string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), suffix) {
			found = append(found, file)
		}
		return nil
	})
	if len(found) != 1 {
		return "", []string{fmt.Sprintf("Codex's rollout of thread %s was found %d times, not once.", thread, len(found))}
	}
	return found[0], nil
}

// redactor drops what is shaped like an Anthropic sign-in or key, as
// lane-redact does for what Claude Code prints, and every secret the run was
// given, such as a ChatGPT sign-in's tokens, wherever they appear.
type redactor struct{ exact *strings.Replacer }

var anthropicSecret = regexp.MustCompile(`sk-ant-[a-z0-9]+-[A-Za-z0-9_-]+`)

const redacted = "[redacted]"

func newRedactor(secrets ...string) redactor {
	var known []string
	for _, secret := range secrets {
		if len(secret) >= 8 && !slices.Contains(known, secret) {
			known = append(known, secret)
		}
	}
	if len(known) == 0 {
		return redactor{}
	}
	// A longer secret goes first, so one inside another is never left in part.
	slices.SortFunc(known, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(known))
	for _, secret := range known {
		pairs = append(pairs, secret, redacted)
	}
	return redactor{exact: strings.NewReplacer(pairs...)}
}

func (r redactor) text(text string) string {
	text = anthropicSecret.ReplaceAllString(text, redacted)
	if r.exact != nil {
		text = r.exact.Replace(text)
	}
	return text
}

// copy writes a redacted copy of the transcript at source to out. It never
// follows a link, nor waits on a FIFO, in the transcript's place.
func (r redactor) copy(source string, out io.Writer) (err error) {
	in, err := os.OpenFile(source, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, in.Close()) }()
	if info, err := in.Stat(); err != nil || !info.Mode().IsRegular() {
		return errors.Join(err, errors.New("the transcript is not a regular file"))
	}
	lines := bufio.NewReader(in)
	writer := bufio.NewWriter(out)
	for {
		line, readErr := lines.ReadString('\n')
		if _, err := writer.WriteString(r.text(line)); err != nil {
			return err
		}
		if readErr == io.EOF {
			return writer.Flush()
		}
		if readErr != nil {
			return readErr
		}
	}
}

// signInSecrets are the tokens of a ChatGPT sign-in, which Codex keeps in a
// file every command of the run can read.
func signInSecrets(data []byte) []string {
	var auth struct {
		APIKey string         `json:"OPENAI_API_KEY"`
		Tokens map[string]any `json:"tokens"`
	}
	if json.Unmarshal(data, &auth) != nil {
		return nil
	}
	secrets := []string{auth.APIKey}
	for _, value := range auth.Tokens {
		if text, ok := value.(string); ok {
			secrets = append(secrets, text)
		}
	}
	return secrets
}

// report is the run's report: what the harness knows of the run, then the
// run's last message.
func (r *runRecord) report(transcript string, subagents int, problems []string) string {
	var text strings.Builder
	fmt.Fprintf(&text, "# kagent run %s\n\n", r.started.Format("2006-01-02 15:04:05Z"))
	agent, err := compiledAgentID(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"))
	if err != nil {
		agent = "unknown"
	}
	fmt.Fprintf(&text, "- Agent: %s\n", agent)
	fmt.Fprintf(&text, "- Harness: %s\n", r.Harness)
	fmt.Fprintf(&text, "- Started: %s\n", r.started.Format(time.RFC3339))
	fmt.Fprintf(&text, "- Ended: %s\n", r.ended.Format(time.RFC3339))
	fmt.Fprintf(&text, "- Outcome: %s\n", r.outcome)
	if uuidShape.MatchString(r.Session) {
		fmt.Fprintf(&text, "- Session: %s\n", r.Session)
	}
	if transcript == "" {
		transcript = "none"
	}
	fmt.Fprintf(&text, "- Transcript: %s\n", transcript)
	fmt.Fprintf(&text, "- Subagent transcripts: %d\n", subagents)
	for _, fact := range r.Facts {
		fmt.Fprintf(&text, "- %s\n", fact)
	}
	if len(problems) != 0 {
		text.WriteString("\n## Not recorded\n\n")
		for _, problem := range problems {
			fmt.Fprintf(&text, "- %s\n", problem)
		}
	}
	text.WriteString("\n## Final message\n\n")
	final := strings.TrimSpace(r.Final)
	if final == "" {
		final = "(none)"
	}
	if len(final) > maxFinalMessage {
		final = final[:maxFinalMessage] + "\n\n(cut at " + fmt.Sprint(maxFinalMessage) + " bytes)"
	}
	text.WriteString(final + "\n")
	return text.String()
}

// saveRecord uploads the run's record to its role's store, then removes the
// records the store no longer keeps. scratch is a private folder for the
// redacted copies.
func (s *stateStore) saveRecord(ctx context.Context, record *runRecord, scratch string, secrets redactor, notice io.Writer) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTime)
	defer cancel()
	date := record.started.Format("2006-01-02")
	stamp := record.started.Format("150405")
	folder := runsFolder + date + "/"
	for _, collection := range []string{runsFolder, folder} {
		if err := s.makeFolder(ctx, collection); err != nil {
			return fmt.Errorf("make %s: %w", collection, err)
		}
	}

	main, subagents, problems := record.locate()
	transcript := ""
	if main != "" {
		name := "transcript-" + stamp + ".jsonl"
		if err := s.upload(ctx, main, folder+name, scratch, secrets); err != nil {
			return fmt.Errorf("save the transcript: %w", err)
		}
		transcript = name
	}
	saved := 0
	if len(subagents) != 0 {
		subfolder := folder + "transcript-" + stamp + "/"
		if err := s.makeFolder(ctx, subfolder); err != nil {
			return fmt.Errorf("make the subagents' folder: %w", err)
		}
		for _, subagent := range subagents {
			if err := s.upload(ctx, subagent.path, subfolder+subagent.name, scratch, secrets); err != nil {
				return fmt.Errorf("save a subagent's transcript: %w", err)
			}
			saved++
		}
	}
	report := secrets.text(record.report(transcript, saved, problems))
	if err := s.put(ctx, folder+"report-"+stamp+".md", strings.NewReader(report), "text/markdown"); err != nil {
		return fmt.Errorf("save the report: %w", err)
	}
	// A record the store keeps too long only costs space, so a failed clean-up
	// is a notice, not a failed run.
	if err := s.pruneRecords(ctx, record.started); err != nil {
		_, _ = fmt.Fprintf(notice, "lane-state: old run records were not removed: %v\n", err)
	}
	return nil
}

func (s *stateStore) makeFolder(ctx context.Context, folder string) error {
	response, err := s.request(ctx, "MKCOL", folder, nil, nil)
	if err != nil {
		return err
	}
	// 405: the folder is there already.
	return closeResponse(response, http.StatusCreated, http.StatusMethodNotAllowed)
}

func (s *stateStore) upload(ctx context.Context, source, target, scratch string, secrets redactor) error {
	file, err := os.CreateTemp(scratch, "record.")
	if err != nil {
		return err
	}
	defer func() { _ = errors.Join(file.Close(), os.Remove(file.Name())) }()
	if err := secrets.copy(source, file); err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	return s.put(ctx, target, io.NewSectionReader(file, 0, info.Size()), "application/jsonl")
}

// put writes one file outside memory/, which needs no lease.
func (s *stateStore) put(ctx context.Context, target string, body io.Reader, contentType string) error {
	response, err := s.request(ctx, http.MethodPut, target, body, http.Header{"Content-Type": {contentType}})
	if err != nil {
		return err
	}
	return closeResponse(response, http.StatusCreated, http.StatusNoContent)
}

// pruneRecords removes each date folder of runs/ more than runRetentionDays
// before the run's own date. It touches nothing else in runs/.
func (s *stateStore) pruneRecords(ctx context.Context, now time.Time) error {
	response, err := s.request(ctx, "PROPFIND", runsFolder, nil, http.Header{"Depth": {"1"}})
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusMultiStatus {
		return closeResponse(response, http.StatusMultiStatus)
	}
	var listing struct {
		Responses []struct {
			Href string `xml:"href"`
		} `xml:"response"`
	}
	decodeErr := xml.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&listing)
	if err := errors.Join(decodeErr, closeResponse(response, http.StatusMultiStatus)); err != nil {
		return err
	}
	cutoff := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -runRetentionDays)
	var errs error
	for _, entry := range listing.Responses {
		location, err := url.Parse(entry.Href)
		if err != nil || !strings.HasSuffix(location.Path, "/") {
			continue
		}
		name := path.Base(location.Path)
		day, err := time.Parse("2006-01-02", name)
		if err != nil || location.Path != runsFolder+name+"/" || !day.Before(cutoff) {
			continue
		}
		response, err := s.request(ctx, http.MethodDelete, location.Path, nil, nil)
		if err == nil {
			err = closeResponse(response, http.StatusNoContent, http.StatusOK)
		}
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("remove %s: %w", location.Path, err))
		}
	}
	return errs
}

// outcomeOf names how the run ended for its report.
func outcomeOf(ctx context.Context, success bool, processErr, leaseErr error) string {
	switch {
	case leaseErr != nil:
		return "failed: the run lost its role's memory"
	case ctx.Err() != nil:
		return "cancelled"
	case success && processErr == nil:
		return "completed"
	default:
		return "failed"
	}
}

// claudeFacts reads what Claude Code's terminal result says about the run.
func claudeFacts(record *runRecord, terminal []byte) {
	var result struct {
		Subtype    string   `json:"subtype"`
		IsError    bool     `json:"is_error"`
		Result     string   `json:"result"`
		Cost       *float64 `json:"total_cost_usd"`
		Turns      *int     `json:"num_turns"`
		DurationMS *int64   `json:"duration_ms"`
	}
	if json.Unmarshal(bytes.TrimSpace(terminal), &result) != nil {
		return
	}
	record.Final = result.Result
	if result.Subtype != "" {
		record.Facts = append(record.Facts, "Claude Code result: "+result.Subtype)
	}
	if result.Cost != nil {
		record.Facts = append(record.Facts, fmt.Sprintf("Cost Claude Code reported (USD): %.4f", *result.Cost))
	}
	if result.Turns != nil {
		record.Facts = append(record.Facts, fmt.Sprintf("Model turns: %d", *result.Turns))
	}
	if result.DurationMS != nil {
		record.Facts = append(record.Facts, fmt.Sprintf("Duration Claude Code reported: %s", (time.Duration(*result.DurationMS)*time.Millisecond).Round(time.Second)))
	}
}
