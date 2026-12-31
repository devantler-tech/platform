package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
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
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// Each Claude Code or Codex run leaves its record in its role's store, beside
// the role's memory: its transcript, its subagents' transcripts and a short
// report, under runs/<UTC date>/, named after the time the run took the role's
// memory (transcript-<HHMMSS>.jsonl.gz, transcript-<HHMMSS>/agent-<id>.jsonl.gz
// and report-<HHMMSS>.md). The Agent Improver reads them through the store's
// read-only reader (devantler-tech/monorepo#5335), which serves runs/ and
// nothing else. A run that cannot leave its record does not report success.
// A turn of kagent's native harness leaves only its report: kagent keeps the
// native harness's turns itself.
//
// The record is saved last, once the run has saved its memory, released the
// role's lease and saved its sign-in, so a slow or interrupted upload holds
// none of them. The runs of one role take its memory one at a time, so no two
// of them name a record after the same second. The report is written last: a
// report means the record is whole.
const (
	runsFolder = "/runs/"
	// The store keeps a role's records for this many days by their UTC date, or
	// for fewer when they pass recordBudget first.
	runRetentionDays = 60
	// The report keeps at most this much of the run's final message.
	maxFinalMessage = 64 << 10
	// A run of a Codex root thread spawns its subagents as threads of their own.
	maxChildThreads = 64
	// The smallest line of the role's private findings a record leaves out.
	minPrivateLine = 12
)

// The role's memory shares the store's volume, and a full volume stops every
// save of it, so the records together stay under recordBudget bytes. A run
// that would pass it first removes the oldest days' records, then leaves only
// its report.
var recordBudget int64 = 768 << 20

// recordRuns is on in the image (main). The tests that check what a run
// records turn it on; the others leave the store's runs/ alone.
var recordRuns = false

// The record is saved within this time. A stopped run is killed seconds after
// it is told to stop, so it saves only its report, within stoppedRecordTime.
var (
	recordTime        = 2 * time.Minute
	stoppedRecordTime = 5 * time.Second
)

// unsavedTranscript stands in the report a failed turn saves before its transcript.
const unsavedTranscript = "The run ended before its transcript was saved."

// kagentSession names the kagent session the turn belongs to, which each harness
// gives (Dockerfile, codex-terminal-frame.patch, lane/lane.go). The job that frees
// dead runs finds a run's own report by it, so every report has it, also the first
// one of a run that is still going (devantler-tech/platform#9066).
const kagentSession = "LANE_KAGENT_SESSION"

const (
	harnessClaude = "claude-code"
	harnessCodex  = "codex"
	harnessNative = "kagent-native"
)

// runRecord is what a turn tells about itself for its record. A run that ends
// before its turn starts leaves no Harness and records nothing.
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

	limits usageLimits
	// paced is a run that ended before any work, so it has no transcript.
	paced bool
	// fast is a Codex run that asks for the model's fast tier.
	fast bool

	// models, efforts and tokens are for the run's row (row.go).
	models, efforts []string
	tokens          *runTokens

	started, ended time.Time
	outcome        string
	leaseLost      bool
	// turnFailed is a turn that ended without success, which its result says.
	turnFailed bool
	// droppedChildren counts the Codex threads past maxChildThreads.
	droppedChildren int
	// secrets are the credentials the run was given; private are the lines of
	// the role's private findings. The record carries neither.
	secrets []string
	private []string
}

var uuidShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// subagentName is the reader's name for a subagent transcript.
var subagentName = regexp.MustCompile(`^agent-[0-9a-f]+\.jsonl$`)

func (r *runRecord) addChild(thread string) {
	if thread == "" || thread == r.Session || slices.Contains(r.Children, thread) {
		return
	}
	if len(r.Children) >= maxChildThreads {
		r.droppedChildren++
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
	if r.paced {
		return "", nil, []string{"The run ended before any work, so there is no transcript."}
	}
	if r.Harness == harnessNative {
		return "", nil, []string{"kagent keeps the turns of its native harness itself, so the run left no transcript here."}
	}
	if !uuidShape.MatchString(r.Session) {
		return "", nil, []string{"The run's stream named no session, so its transcript was not found."}
	}
	switch r.Harness {
	case harnessClaude:
		home := configHome("CLAUDE_CONFIG_DIR", ".claude")
		matches, _ := filepath.Glob(filepath.Join(home, "projects", "*", r.Session+".jsonl"))
		found := regularFiles(matches)
		if len(matches) != 1 {
			return "", nil, []string{fmt.Sprintf("Claude Code's transcript of session %s was found %d times, not once.", r.Session, len(matches))}
		}
		if len(found) != 1 {
			return "", nil, []string{fmt.Sprintf("Claude Code's transcript of session %s is not a plain file.", r.Session)}
		}
		main = found[0]
		// Claude Code keeps a session's subagents beside it, one file each, already
		// named as the reader expects.
		listed, _ := filepath.Glob(filepath.Join(filepath.Dir(main), r.Session, "subagents", "*.jsonl"))
		files := regularFiles(listed)
		for _, file := range files {
			if name := filepath.Base(file); subagentName.MatchString(name) {
				subagents = append(subagents, transcriptFile{file, name})
			} else {
				problems = append(problems, "A subagent transcript with an unexpected name was left out.")
			}
		}
		if left := len(listed) - len(files); left != 0 {
			problems = append(problems, fmt.Sprintf("%d subagent transcripts that are not plain files were left out.", left))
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
		if r.droppedChildren != 0 {
			problems = append(problems, fmt.Sprintf("%d subagent threads past the first %d were left out.", r.droppedChildren, maxChildThreads))
		}
	}
	return main, subagents, problems
}

// regularFiles keeps the paths that are plain files, not links or anything else.
func regularFiles(paths []string) []string {
	var files []string
	for _, file := range paths {
		if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() {
			files = append(files, file)
		}
	}
	return files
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

// privateLines are the lines of the role's private findings in its memory
// folder. A transcript holds what its run read and wrote, so these lines are
// left out of the record wherever they appear, as they are and as JSON writes
// them. Only the same words are caught: a run that put them otherwise is not.
func privateLines(workspace string) []string {
	var lines []string
	for _, name := range []string{"private-findings.md", filepath.Join("memory", "private-findings.md")} {
		file := filepath.Join(workspace, name)
		if info, err := os.Lstat(file); err != nil || !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			for _, marker := range []string{"- ", "* ", "+ "} {
				line = strings.TrimPrefix(line, marker)
			}
			if utf8.RuneCountInString(line) < minPrivateLine {
				continue
			}
			// A tool's output is JSON inside a JSON transcript line, so the
			// words may be escaped twice.
			lines = append(lines, line, jsonText(line), jsonText(jsonText(line)))
		}
	}
	return lines
}

// jsonText is text as a JSON string holds it, without its quotes: what
// Claude Code and Codex write into their transcripts.
func jsonText(text string) string {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(text) != nil {
		return text
	}
	quoted := bytes.TrimSuffix(encoded.Bytes(), []byte("\n"))
	return string(quoted[1 : len(quoted)-1])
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
	slices.SortStableFunc(known, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(known))
	for _, secret := range known {
		pairs = append(pairs, secret, redacted)
	}
	return redactor{exact: strings.NewReplacer(pairs...)}
}

// text drops the exact secrets and private lines first, so a key inside one
// is never changed by the pattern before the whole is matched.
func (r redactor) text(text string) string {
	if r.exact != nil {
		text = r.exact.Replace(text)
	}
	return anthropicSecret.ReplaceAllString(text, redacted)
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
	if session := os.Getenv(kagentSession); uuidShape.MatchString(session) {
		fmt.Fprintf(&text, "- kagent session: %s\n", session)
	}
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
	for _, fact := range append(slices.Clone(r.Facts), r.limits.facts()...) {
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
		final = strings.ToValidUTF8(final[:maxFinalMessage], "") + "\n\n(cut at " + fmt.Sprint(maxFinalMessage) + " bytes)"
	}
	text.WriteString(final + "\n")
	return text.String()
}

// saveRunRecord saves the record of a run that has ended with runErr, if the
// run's harness keeps one.
func saveRunRecord(ctx context.Context, store *stateStore, record *runRecord, runErr error, notice io.Writer) error {
	if !recordRuns || record.Harness == "" {
		return nil
	}
	record.outcome = outcomeOf(ctx, runErr, record.leaseLost, record.turnFailed)
	budget, reportOnly := recordTime, false
	if ctx.Err() != nil {
		budget, reportOnly = stoppedRecordTime, true
	}
	var recordErrors []error
	if err := store.saveRecord(ctx, record, budget, reportOnly, notice); err != nil {
		recordErrors = append(recordErrors, fmt.Errorf("record the run: %w", err))
	}
	// The summary is useful even if a report or transcript could not be uploaded.
	if err := store.saveRow(ctx, record); err != nil {
		recordErrors = append(recordErrors, fmt.Errorf("record the run's row: %w", err))
	}
	return errors.Join(recordErrors...)
}

// recordFile is a redacted, compressed copy of one transcript, ready to upload.
type recordFile struct {
	path, target string
	size         int64
}

// saveRecord uploads the run's record to its role's store within budget. A
// reportOnly record is the report alone.
func (s *stateStore) saveRecord(ctx context.Context, record *runRecord, budget time.Duration, reportOnly bool, notice io.Writer) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	scratch, err := os.MkdirTemp("", "lane-record.")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	secrets := newRedactor(append(slices.Clone(record.secrets), record.private...)...)

	date := record.started.Format("2006-01-02")
	stamp := record.started.Format("150405")
	folder := runsFolder + date + "/"
	for _, collection := range []string{runsFolder, folder} {
		if err := s.makeFolder(ctx, collection); err != nil {
			return fmt.Errorf("make %s: %w", collection, err)
		}
	}

	reportFile := folder + "report-" + stamp + ".md"
	if record.turnFailed && !reportOnly {
		// kagent may have cancelled the turn. It then kills this process within
		// seconds, before a long transcript is saved, so a report goes first. The
		// whole report replaces it below, and its failure is the one that counts.
		early := secrets.text(record.report("", 0, []string{unsavedTranscript}))
		_ = s.put(ctx, reportFile, strings.NewReader(early), "text/markdown")
	}

	var problems []string
	var files []recordFile
	transcript, saved := "", 0
	if reportOnly {
		problems = append(problems, "The run was told to stop, so it saved this report and no transcript.")
	} else {
		var prepared []string
		files, transcript, prepared = prepareRecord(record, folder, stamp, scratch, secrets, notice)
		problems = append(problems, prepared...)
		var needed int64
		for _, file := range files {
			needed += file.size
		}
		fits, err := s.makeRoom(ctx, record.started, needed)
		switch {
		case err != nil:
			_, _ = fmt.Fprintf(notice, "lane-state: the store's records were not checked: %v\n", err)
			problems = append(problems, "The store's records could not be checked for space, so no transcript was saved.")
			files, transcript = nil, ""
		case !fits:
			problems = append(problems, "The store's space for records is full, so no transcript was saved.")
			files, transcript = nil, ""
		}
	}
	subfolder := folder + "transcript-" + stamp + "/"
	madeSubfolder := false
	for _, file := range files {
		subagent := strings.HasPrefix(file.target, subfolder)
		if subagent && !madeSubfolder {
			if err := s.makeFolder(ctx, subfolder); err != nil {
				return fmt.Errorf("make the subagents' folder: %w", err)
			}
			madeSubfolder = true
		}
		if err := s.upload(ctx, file); err != nil {
			return fmt.Errorf("save %s: %w", strings.TrimPrefix(file.target, folder), err)
		}
		if subagent {
			saved++
		}
	}
	report := secrets.text(record.report(transcript, saved, problems))
	if err := s.put(ctx, reportFile, strings.NewReader(report), "text/markdown"); err != nil {
		return fmt.Errorf("save the report: %w", err)
	}
	return nil
}

// prepareRecord makes the redacted, compressed copies of the run's
// transcripts in scratch. It names the main transcript's file, and what it
// could not prepare goes into the report.
func prepareRecord(record *runRecord, folder, stamp, scratch string, secrets redactor, notice io.Writer) (files []recordFile, transcript string, problems []string) {
	main, subagents, problems := record.locate()
	if main != "" {
		name := "transcript-" + stamp + ".jsonl.gz"
		if file, err := compress(main, folder+name, scratch, secrets); err != nil {
			_, _ = fmt.Fprintf(notice, "lane-state: the transcript was not copied: %v\n", err)
			problems = append(problems, "The run's transcript could not be read.")
		} else {
			files, transcript = append(files, file), name
		}
	}
	for _, subagent := range subagents {
		target := folder + "transcript-" + stamp + "/" + subagent.name + ".gz"
		file, err := compress(subagent.path, target, scratch, secrets)
		if err != nil {
			_, _ = fmt.Fprintf(notice, "lane-state: a subagent transcript was not copied: %v\n", err)
			problems = append(problems, "A subagent transcript could not be read.")
			continue
		}
		files = append(files, file)
	}
	return files, transcript, problems
}

// compress writes a redacted, gzipped copy of source into scratch.
func compress(source, target, scratch string, secrets redactor) (recordFile, error) {
	file, err := os.CreateTemp(scratch, "record.")
	if err != nil {
		return recordFile{}, err
	}
	zipped := gzip.NewWriter(file)
	copyErr := secrets.copy(source, zipped)
	err = errors.Join(copyErr, zipped.Close())
	info, statErr := file.Stat()
	err = errors.Join(err, statErr, file.Close())
	if err != nil {
		return recordFile{}, err
	}
	return recordFile{path: file.Name(), target: target, size: info.Size()}, nil
}

func (s *stateStore) makeFolder(ctx context.Context, folder string) error {
	response, err := s.request(ctx, "MKCOL", folder, nil, nil)
	if err != nil {
		return err
	}
	// rclone answers 201 for a folder that is there already; WebDAV's own
	// answer is 405.
	return closeResponse(response, http.StatusCreated, http.StatusMethodNotAllowed)
}

func (s *stateStore) upload(ctx context.Context, file recordFile) error {
	in, err := os.Open(file.path)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	return s.put(ctx, file.target, io.NewSectionReader(in, 0, file.size), "application/gzip")
}

// put writes one file outside memory/, which needs no lease.
func (s *stateStore) put(ctx context.Context, target string, body io.Reader, contentType string) error {
	response, err := s.request(ctx, http.MethodPut, target, body, http.Header{"Content-Type": {contentType}})
	if err != nil {
		return err
	}
	return closeResponse(response, http.StatusCreated, http.StatusNoContent)
}

// makeRoom removes each date folder of runs/ more than runRetentionDays
// before the run's own date, then, while the records and needed more bytes
// would pass recordBudget, the oldest date folder before the run's own. It
// says whether needed more bytes now fit. It touches nothing else in runs/,
// and what it cannot read is an error, never room.
func (s *stateStore) makeRoom(ctx context.Context, now time.Time, needed int64) (bool, error) {
	days, total, err := s.listRecords(ctx)
	if err != nil {
		return false, err
	}
	today := now.UTC().Format("2006-01-02")
	cutoff := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -runRetentionDays).Format("2006-01-02")
	names := make([]string, 0, len(days))
	for name := range days {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if name >= today || (name >= cutoff && total+needed <= recordBudget) {
			break
		}
		response, err := s.request(ctx, http.MethodDelete, runsFolder+name+"/", nil, nil)
		if err == nil {
			err = closeResponse(response, http.StatusNoContent, http.StatusOK)
		}
		if err != nil {
			return false, fmt.Errorf("remove %s: %w", name, err)
		}
		total -= days[name]
	}
	return total+needed <= recordBudget, nil
}

// listRecords reads the size of every date folder of runs/ and of all runs/
// holds.
func (s *stateStore) listRecords(ctx context.Context) (map[string]int64, int64, error) {
	response, err := s.request(ctx, "PROPFIND", runsFolder, nil, http.Header{"Depth": {"infinity"}})
	if err != nil {
		return nil, 0, err
	}
	if response.StatusCode != http.StatusMultiStatus {
		return nil, 0, closeResponse(response, http.StatusMultiStatus)
	}
	var listing struct {
		Responses []struct {
			Href   string `xml:"href"`
			Length string `xml:"propstat>prop>getcontentlength"`
		} `xml:"response"`
	}
	decodeErr := xml.NewDecoder(io.LimitReader(response.Body, 64<<20)).Decode(&listing)
	if err := errors.Join(decodeErr, closeResponse(response, http.StatusMultiStatus)); err != nil {
		return nil, 0, err
	}
	days := map[string]int64{}
	var total int64
	listed := false
	for _, entry := range listing.Responses {
		location, err := url.Parse(entry.Href)
		if err != nil {
			return nil, 0, fmt.Errorf("read the listing of runs/: %w", err)
		}
		if location.Path == runsFolder {
			listed = true
			continue
		}
		rest, ok := strings.CutPrefix(location.Path, runsFolder)
		if !ok {
			return nil, 0, fmt.Errorf("the listing of runs/ names %s", location.Path)
		}
		var size int64
		if entry.Length != "" {
			if size, err = strconv.ParseInt(entry.Length, 10, 64); err != nil || size < 0 {
				return nil, 0, fmt.Errorf("the listing of runs/ gives %s a size of %q", location.Path, entry.Length)
			}
		}
		total += size
		day, _, _ := strings.Cut(rest, "/")
		if _, err := time.Parse("2006-01-02", day); err == nil && strings.Contains(rest, "/") {
			days[day] += size
		}
	}
	if !listed {
		return nil, 0, errors.New("the listing of runs/ does not name runs/")
	}
	return days, total, nil
}

// outcomeOf names how the run ended for its report.
func outcomeOf(ctx context.Context, runErr error, leaseLost, turnFailed bool) string {
	switch {
	case leaseLost:
		return "failed: the run lost its role's memory"
	case runErr == nil && !turnFailed:
		// A stop that came after the run had finished does not change how it
		// ended.
		return "completed"
	case ctx.Err() != nil:
		return "cancelled"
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
