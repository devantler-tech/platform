package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

type codexFrame struct {
	ID     json.RawMessage
	Method string
	Result json.RawMessage
	Params json.RawMessage
}

type codexTurn struct {
	ID     string
	Status string
	// Error is what Codex says of a turn that did not complete. Only its class
	// is read: the message is the provider's own text.
	Error *struct{ CodexErrorInfo json.RawMessage }
}

// codexErrorShape is the name of a variant of Codex's CodexErrorInfo, which
// app-server writes in camelCase: as a string, or as the one key of an object
// that holds the variant's fields.
var codexErrorShape = regexp.MustCompile(`^[a-z][A-Za-z0-9]{0,63}$`)

// codexErrorClass is the class Codex gave a turn that did not complete, named
// as the run's rollout names it (usage_limit_exceeded), or "" when Codex gave
// none. It is never the error's text: a value of any other shape is "other",
// as Codex itself reads one it does not know.
func codexErrorClass(info json.RawMessage) string {
	var name string
	var variant map[string]json.RawMessage
	switch {
	case len(info) == 0 || string(info) == "null":
		return ""
	case json.Unmarshal(info, &name) == nil:
	case json.Unmarshal(info, &variant) == nil && len(variant) == 1:
		for key := range variant {
			name = key
		}
	}
	if !codexErrorShape.MatchString(name) {
		return "other"
	}
	var class strings.Builder
	for _, letter := range []byte(name) {
		if 'A' <= letter && letter <= 'Z' {
			class.WriteByte('_')
			letter += 'a' - 'A'
		}
		class.WriteByte(letter)
	}
	return class.String()
}

// Each app-server process belongs to one kagent turn. Record the request
// before forwarding it so its reply and notifications can arrive in any order.
type codexInvocation struct {
	checkout string
	mu       sync.Mutex
	threadID string
	startID  string
	// effort is the level this Agent is given, or "" for the harness's own.
	effort string
	// models, efforts, tokens and turnID are only used by the goroutine that reads the stream.
	models  codexModels
	efforts codexEfforts
	tokens  codexTokens
	turnID  string
}

func (i *codexInvocation) send(in io.Reader, out io.Writer) error {
	frames := codexFrames(in)
	for frames.Scan() {
		request := frames.Bytes()
		var frame codexFrame
		if err := json.Unmarshal(request, &frame); err != nil {
			return errors.New("invalid app-server request")
		}
		if i.checkout != "" && (frame.Method == "thread/start" || frame.Method == "thread/resume") {
			routed, err := codexRequestWith(request, frame.Params, "cwd", i.checkout)
			if err != nil {
				return err
			}
			request = routed
		}
		if frame.Method == "turn/start" {
			var start struct{ ThreadID string }
			if err := json.Unmarshal(frame.Params, &start); err != nil || start.ThreadID == "" || len(frame.ID) == 0 || string(frame.ID) == "null" {
				return errors.New("invalid app-server turn start")
			}
			i.mu.Lock()
			if i.startID != "" {
				i.mu.Unlock()
				return errors.New("app-server received a second turn start")
			}
			i.threadID, i.startID = start.ThreadID, string(frame.ID)
			i.mu.Unlock()
			if i.effort != "" {
				routed, err := codexRequestWith(request, frame.Params, "effort", i.effort)
				if err != nil {
					return err
				}
				request = routed
			}
		}
		if _, err := out.Write(append(request, '\n')); err != nil {
			return err
		}
	}
	return frames.Err()
}

// codexRequestWith sets one parameter of a request. Kagent passes its workspace
// root explicitly: the checkout replaces it for both the app-server process and
// the native thread, so Codex loads its AGENTS.md. Kagent names no reasoning
// level: a turn gets the one its Agent is given.
func codexRequestWith(request, paramsJSON []byte, name, value string) ([]byte, error) {
	var params map[string]json.RawMessage
	if err := json.Unmarshal(paramsJSON, &params); err != nil || params == nil {
		return nil, errors.New("invalid app-server request parameters")
	}
	params[name], _ = json.Marshal(value)
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(request, &frame); err != nil {
		return nil, errors.New("invalid app-server request")
	}
	frame["params"], _ = json.Marshal(params)
	return json.Marshal(frame)
}

func (i *codexInvocation) identity() (string, string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.threadID, i.startID
}

func runCodex(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, workspace string, record *runRecord) ([]byte, bool, error) {
	record.Harness = harnessCodex
	checkout := os.Getenv("LANE_CODEX_CHECKOUT")
	effort, err := agentEffort(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"), os.Getenv(effortsVariable))
	if err != nil {
		return nil, false, err
	}
	if record.fast {
		args = slices.Insert(slices.Clone(args), 1, "-c", `service_tier="priority"`)
	}
	args = slices.Insert(slices.Clone(args), 1, helperArguments(helpersAllowed(os.Getenv(helpersVariable)))...)
	command := exec.CommandContext(ctx, args[0], args[1:]...)
	command.Dir = checkout
	command.WaitDelay = time.Second
	if workspace != "" { // An Agent without a role has no memory.
		command.Env = append(os.Environ(), "LANE_MEMORY_DIR="+workspace, fmt.Sprintf("%s=%d", helpersStartedVariable, record.started.Unix()))
		command.Env = append(command.Env, scratchFolder()...)
	}
	var back *sendBack
	if workspace != "" {
		var closeBack func()
		back, closeBack = openSendBack(ctx, record)
		defer closeBack()
		command.Env = append(command.Env, back.environment()...)
	}
	input, err := command.StdinPipe()
	if err != nil {
		return nil, false, err
	}
	stream, writer := io.Pipe()
	defer func() {
		_ = input.Close()
		_ = stream.Close()
	}()
	command.Stdout = writer
	command.Stderr = io.MultiWriter(stderr)
	if err := command.Start(); err != nil {
		_ = writer.Close()
		return nil, false, err
	}
	invocation := &codexInvocation{checkout: checkout, effort: effort}
	answers := &lockedWriter{to: input}
	if effort != "" {
		invocation.efforts.add(effort)
	}
	if stdin == nil {
		_ = input.Close()
	} else {
		go func() {
			err := invocation.send(stdin, answers)
			_ = input.Close()
			if err != nil && !errors.Is(err, os.ErrClosed) && !errors.Is(err, syscall.EPIPE) {
				_ = writer.CloseWithError(err)
				_ = command.Process.Kill()
			}
		}()
	}
	waited := make(chan error, 1)
	go func() {
		err := command.Wait()
		_ = writer.Close()
		waited <- err
	}()
	terminal, success, readErr := readCodex(stream, stdout, invocation, answers, func() { _ = input.Close() }, record, back)
	// The root thread is known once the turn started; it is no subagent.
	record.Session, _ = invocation.identity()
	record.Children = slices.DeleteFunc(record.Children, func(thread string) bool { return thread == record.Session })
	if readErr != nil {
		_ = stream.Close()
		_ = command.Process.Kill()
	}
	waitErr := <-waited
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if success {
		// The note goes out with the completion it belongs to, right before it.
		sessions := filepath.Join(configHome("CODEX_HOME", ".codex"), "sessions")
		invocation.efforts.readRoot(sessions, record.Session, invocation.turnID)
		for _, child := range record.Children {
			invocation.readChild(sessions, child)
		}
		if record.droppedChildren != 0 {
			invocation.readChild(sessions, "")
		}
		if record.droppedChildren == 0 {
			record.tokens = invocation.tokens.sum(record.Session, invocation.turnID, record.Children)
		}
		record.models, record.efforts = invocation.models, invocation.efforts
		terminal = append(invocation.note(record.Session, record.limits.line(), record.tokens.line()), terminal...)
	}
	return terminal, success, errors.Join(readErr, waitErr)
}

var codexModelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// codexModels collects the models of one turn: the one Codex opened the root
// thread with, one the provider answered with in its place, and those of the
// subagents. Codex reports the second only when the provider names another model.
type codexModels []string

func (m *codexModels) add(model string) {
	if codexModelName.MatchString(model) && !slices.Contains(*m, model) {
		*m = append(*m, model)
	}
}

func (i *codexInvocation) read(frame codexFrame) {
	switch {
	case frame.Method == "" && len(frame.Result) != 0:
		var opened struct {
			Model           string
			ReasoningEffort string
			Thread          struct{ ID string }
		}
		if json.Unmarshal(frame.Result, &opened) == nil && opened.Thread.ID != "" {
			i.models.add(opened.Model)
			// The thread's own level, unless this turn was given another.
			if i.effort == "" && opened.ReasoningEffort != "" {
				i.efforts.add(opened.ReasoningEffort)
			}
		}
	case frame.Method == "thread/tokenUsage/updated":
		i.tokens.read(frame.Params)
	case frame.Method == "model/rerouted":
		var rerouted struct{ ToModel string }
		if json.Unmarshal(frame.Params, &rerouted) == nil {
			i.models.add(rerouted.ToModel)
		}
	}
}

// readChild adds the models and levels in a subagent's rollout. Its frames name
// none. Codex writes a turn_context line for every turn of a thread. A subagent
// whose model cannot be read is listed as such, so the note never hides one.
func (i *codexInvocation) readChild(sessions, thread string) {
	unknown := "a model of a subagent that was not found"
	if uuidShape.MatchString(thread) {
		if path, _ := codexRollout(sessions, thread); path != "" {
			if turns := rolloutTurns(path); len(turns) != 0 {
				for _, turn := range turns {
					i.models.add(turn.Model)
					i.efforts.add(turn.Effort)
				}
				return
			}
		}
	}
	if !slices.Contains(i.models, unknown) {
		i.models = append(i.models, unknown)
	}
	i.efforts.add(unknownEffort)
}

type rolloutTurn struct {
	TurnID string `json:"turn_id"`
	Model  string
	Effort string
}

// rolloutTurns returns nothing for a rollout it cannot read to its end.
func rolloutTurns(path string) []rolloutTurn {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	var turns []rolloutTurn
	for lines := json.NewDecoder(file); ; {
		var line struct {
			Type    string
			Payload json.RawMessage
		}
		if err := lines.Decode(&line); errors.Is(err, io.EOF) {
			return turns
		} else if err != nil {
			return nil
		}
		if line.Type != "turn_context" {
			continue
		}
		var turn rolloutTurn
		if json.Unmarshal(line.Payload, &turn) != nil || !codexModelName.MatchString(turn.Model) {
			return nil
		}
		turns = append(turns, turn)
	}
}

// note is a message frame with the lines the native harness ends its turns with
// too (lane/model.go): the models, unless Codex named none, the reasoning
// levels, and the plan's week and the tokens when they are known. Kagent keeps the text of a run and
// none of what is behind it.
func (i *codexInvocation) note(threadID string, known ...string) []byte {
	lines := i.efforts.line()
	if m := i.models; len(m) != 0 && codexModelName.MatchString(m[0]) {
		lines = "[lane] this turn was served by " + strings.Join(m, ", ") + "\n" + lines
	}
	for _, line := range known {
		if line != "" {
			lines += "\n" + line
		}
	}
	frame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "item/agentMessage/delta", "params": map[string]string{
		"threadId": threadID, "turnId": i.turnID, "itemId": "lane-model",
		"delta": "\n" + lines + "\n",
	}})
	return append(frame, '\n')
}

func codexFrames(in io.Reader) *bufio.Scanner {
	frames := bufio.NewScanner(in)
	frames.Buffer(make([]byte, 64<<10), 16<<20)
	return frames
}

// asksToRun says whether Codex asks before it runs a command or changes a file.
// kagent's policy for a thread refuses instead of asking, and its driver ends the
// turn on a question it does not know. Codex 0.180.0 asks all the same about a
// command it takes for dangerous, like a forced rm. Such a question is answered
// with the refusal the policy means: the model is told, and the turn goes on.
func asksToRun(frame codexFrame) bool {
	asks := frame.Method == "item/commandExecution/requestApproval" || frame.Method == "item/fileChange/requestApproval"
	return asks && len(frame.ID) != 0 && string(frame.ID) != "null"
}

// lockedWriter keeps the driver's requests and our own answers apart.
type lockedWriter struct {
	mu sync.Mutex
	to io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.to.Write(p)
}

func readCodex(in io.Reader, out io.Writer, invocation *codexInvocation, answers io.Writer, stop func(), record *runRecord, back *sendBack) ([]byte, bool, error) {
	var acknowledgedTurn string
	var completed codexTurn
	var terminal []byte
	refused := 0
	frames := codexFrames(in)
	for frames.Scan() {
		var frame codexFrame
		if err := json.Unmarshal(frames.Bytes(), &frame); err != nil {
			return nil, false, errors.New("invalid app-server frame")
		}
		if asksToRun(frame) {
			refused++
			if _, err := fmt.Fprintf(answers, `{"jsonrpc":"2.0","id":%s,"result":{"decision":"decline"}}`+"\n", frame.ID); err != nil {
				return nil, false, fmt.Errorf("refuse a command Codex asked about: %w", err)
			}
			continue
		}
		invocation.read(frame)
		if frame.Method == "account/rateLimits/updated" {
			back.guard(func() { record.limits.readCodex(frame.Params) })
		}
		rootThread, startID := invocation.identity()
		if frame.Method == "" && startID != "" && string(frame.ID) == startID && len(frame.Result) != 0 {
			var result struct{ Turn codexTurn }
			if err := json.Unmarshal(frame.Result, &result); err != nil || result.Turn.ID == "" || acknowledgedTurn != "" {
				return nil, false, errors.New("invalid app-server turn response")
			}
			acknowledgedTurn = result.Turn.ID
			back.guard(func() { record.Session = rootThread })
			if completed.ID != "" {
				if completed.ID != acknowledgedTurn {
					return nil, false, errors.New("app-server completed a different turn")
				}
				stop()
			}
		}
		if strings.HasPrefix(frame.Method, "turn/") || strings.HasPrefix(frame.Method, "item/") {
			var params struct {
				ThreadID string
				Turn     codexTurn
				Item     struct {
					Type          string
					Text          string
					Command       string
					AgentThreadID string
					// ReceiverThreadIDs are the subagents a call of the older tools is about.
					ReceiverThreadIDs []string
				}
			}
			if err := json.Unmarshal(frame.Params, &params); err != nil {
				return nil, false, errors.New("invalid app-server notification")
			}
			if frame.Method == "item/completed" && params.Item.Type == "commandExecution" {
				back.sawCommand(params.Item.Command)
			}
			// For the record: the threads the run spawned, and the root's last message.
			for _, child := range append(params.Item.ReceiverThreadIDs, params.Item.AgentThreadID) {
				record.addChild(child)
			}
			if params.ThreadID != rootThread {
				record.addChild(params.ThreadID)
			} else if frame.Method == "item/completed" && params.Item.Type == "agentMessage" {
				record.Final = params.Item.Text
			}
			if terminal != nil && params.ThreadID == rootThread {
				return nil, false, errors.New("activity after app-server completion")
			}
			if frame.Method == "turn/completed" {
				if rootThread == "" || params.ThreadID == "" || params.Turn.ID == "" {
					return nil, false, errors.New("unbound app-server completion")
				}
				if params.ThreadID == rootThread {
					if acknowledgedTurn != "" && params.Turn.ID != acknowledgedTurn {
						return nil, false, errors.New("app-server completed a different turn")
					}
					terminal = append(append([]byte(nil), frames.Bytes()...), '\n')
					invocation.turnID = params.Turn.ID
					completed = params.Turn
					if acknowledgedTurn != "" {
						stop()
					}
					continue
				}
			}
		}
		if _, err := out.Write(append(frames.Bytes(), '\n')); err != nil {
			return nil, false, err
		}
	}
	if err := frames.Err(); err != nil {
		return nil, false, err
	}
	if terminal == nil || acknowledgedTurn == "" {
		return nil, false, errors.New("app-server ended without root turn completion")
	}
	record.Facts = append(record.Facts, "Codex turn status: "+completed.Status)
	if refused != 0 {
		record.Facts = append(record.Facts, fmt.Sprintf("Commands and edits Codex asked about, all refused: %d", refused))
	}
	// A turn the provider refused, such as one past the plan's usage limit,
	// says so here rather than only in its transcript.
	if completed.Status != "completed" && completed.Error != nil {
		if class := codexErrorClass(completed.Error.CodexErrorInfo); class != "" {
			record.Facts = append(record.Facts, "Codex error: "+class)
		}
	}
	return terminal, completed.Status == "completed", nil
}
