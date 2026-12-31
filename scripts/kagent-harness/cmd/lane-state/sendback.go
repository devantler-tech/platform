package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// An Engineer's run that ends its turn while work can start is sent back to it.
// Claude Code and Codex both ask a stop hook before they end a turn, and a hook
// that answers with a reason keeps the same conversation going. Their hook is
// this program (askStop): it passes the question to the lane-state that runs the
// turn, which knows the run's time and limits and decides here. Whatever goes
// wrong on the way, the run ends as it would without the hook.
const (
	// sendBackVariable is how often a run may be sent back. The wrappers pass it
	// on only for a scheduled run of the Engineer. Without it no run is.
	sendBackVariable = "LANE_SEND_BACK"
	// stopSocketVariable names the socket on which the hook asks.
	stopSocketVariable = "LANE_STOP_SOCKET"
	// sendBackTime is how old a run may be to start another item. The schedules end a run
	// after four hours.
	sendBackTime = 2 * time.Hour
	// sendBackShare is the share of a limit, in percent, that leaves too little for an item.
	sendBackShare = 95
	maxStopInput  = 4 << 20
)

// readyTime bounds the question what can start. The answer takes about ten
// seconds. The hooks' own time limit, two minutes, is longer.
var readyTime = 90 * time.Second

// startable is the count in the first line of the portfolio's ready list.
var startable = regexp.MustCompile(`^board-flow-fields: [^\n]* startable=([0-9]+) `)

// refill is the line with which that list says that it holds too little.
var refill = regexp.MustCompile(`(?m)^refill - `)

// refillFirst is added for a run that finds the list too short. Many of its items can wait
// for an approval, a date or another role, so a count above zero doesn't mean that any can start.
const refillFirst = "The list has a `refill` line, so it is too short. An item that waits for an approval, a date, a measurement or another role doesn't count as one that can start. " +
	"When you find none that can, do what *Keep the list filled* in that guide says now: move the best Backlog issues to Ready and write the missing ones, business and growth first. Then claim one of them. " +
	"An empty list is no reason to end. "

// shipping matches a command that opens, changes or finishes something on
// GitHub. A comment or a claim is none of these.
var shipping = regexp.MustCompile(`\bgit\b[^\n|;&]*\spush\b|\bgh\s+(pr|issue)\s+(create|edit|merge|ready|close|reopen)\b|\bgh\s+(workflow\s+run|run\s+rerun)\b|\bgh\s+api\b[^\n|;&]*(-X|--method)[ =]?(POST|PUT|PATCH|DELETE)\b|\bcreateCommitOnBranch\b`)

// sendBack is what a run's stop hook is decided on. The goroutine that reads the
// turn's stream writes it too, so every use of it and of the record's limits
// holds the lock. A nil one belongs to a run that is never sent back.
type sendBack struct {
	mu       sync.Mutex
	limit    int
	times    int
	shipped  int // the commands so far that change something on GitHub
	before   int // shipped when the run was last sent back
	why      string
	checkout string
	record   *runRecord
	socket   string
}

// stopQuestion is what both programs tell a stop hook, as far as it counts here.
type stopQuestion struct {
	Session string `json:"session_id"`
	// Background are Claude Code's helpers and commands that still run. The turn
	// goes on when they end.
	Background []struct{ Status string } `json:"background_tasks"`
}

// openSendBack listens for the hook of a run that may be sent back. Every
// problem leaves the run without one.
func openSendBack(ctx context.Context, record *runRecord) (*sendBack, func()) {
	setting := os.Getenv(sendBackVariable)
	if setting == "" {
		return nil, func() {}
	}
	limit, err := strconv.Atoi(setting)
	if err != nil || limit < 1 || limit > 10 {
		record.Facts = append(record.Facts, "Sent back to work: never, because the lane's setting is not valid")
		return nil, func() {}
	}
	folder, err := os.MkdirTemp("", "lane-stop.")
	if err != nil {
		return nil, func() {}
	}
	b := &sendBack{limit: limit, checkout: os.Getenv("LANE_CODEX_CHECKOUT"), record: record, socket: filepath.Join(folder, "s"),
		why: "its turn ended without the question"}
	listener, err := net.Listen("unix", b.socket)
	if err != nil {
		_ = os.RemoveAll(folder)
		return nil, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			b.serve(ctx, connection)
		}
	}()
	return b, func() {
		cancel()
		_ = listener.Close()
		<-done
		_ = os.RemoveAll(folder)
		b.mu.Lock()
		defer b.mu.Unlock()
		record.Facts = append(record.Facts, fmt.Sprintf("Sent back to work: %d of at most %d times; the run ended because %s", b.times, b.limit, b.why))
	}
}

func (b *sendBack) serve(ctx context.Context, connection net.Conn) {
	defer func() { _ = connection.Close() }()
	_ = connection.SetDeadline(time.Now().Add(readyTime + 10*time.Second))
	// Linux takes the answer back when a connection is closed with a part of the
	// question unread, so all of it is read first.
	input, err := io.ReadAll(io.LimitReader(connection, maxStopInput+1))
	var question stopQuestion
	if err != nil || json.Unmarshal(input, &question) != nil {
		return
	}
	if reason := b.decide(ctx, question, time.Now()); reason != "" {
		_ = json.NewEncoder(connection).Encode(map[string]string{"decision": "block", "reason": reason})
	}
}

// decide returns what the agent is told when it must go on, or nothing.
func (b *sendBack) decide(ctx context.Context, question stopQuestion, now time.Time) string {
	if !b.asks(question) {
		return ""
	}
	why := b.mustEnd(now)
	ready, short := 0, ""
	if why == "" {
		ready, short, why = countReady(ctx, b.checkout)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if why != "" {
		b.why = why
		return ""
	}
	b.times++
	b.before = b.shipped
	b.why = "it did not ask again"
	return fmt.Sprintf("Don't end the run yet. It has time and room in its plan left, and this many items on the Ready list can start now: %d. "+
		"Read `.claude/scripts/board-flow-fields.sh --ready --limit 0`. When the first item has to wait, look at the ones after it. "+
		"When only the board's limits hold you back, *One more when nothing can move* in the work selection guide says when you may still start one item. "+
		"Claim one that can start, as the work selection guide says, and bring it as far as it goes. "+
		"Claims, reviews and the limit on new drafts stay as the guides say. "+short+
		"When there is still none, name what each one you looked at waits for, and end. Your last message is the report of the whole run.", ready)
}

// asks says whether the question is about the run's own turn, and about its end.
func (b *sendBack) asks(question stopQuestion) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if question.Session == "" || (b.record.Session != "" && question.Session != b.record.Session) {
		return false
	}
	return len(question.Background) == 0
}

// mustEnd says why the run ends whatever is ready. The plan's week is judged as
// it is before a run (checkPace), so a run that was let in because its limit
// cannot be read goes on for the same reason.
func (b *sendBack) mustEnd(now time.Time) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.times >= b.limit:
		return "that is the most a run is sent back"
	case b.times > 0 && b.shipped == b.before:
		return "it changed nothing since it was last sent back"
	case now.Sub(b.record.started) > sendBackTime:
		return "too little of its time was left"
	}
	for _, w := range b.record.limits.windows {
		if w.Used >= sendBackShare && w.Resets.After(now) {
			return "one of its plan's limits is nearly used up"
		}
	}
	if setting, err := paceSetting(); err == nil {
		if ahead, _, _ := paceOf(&b.record.limits, now, setting); ahead {
			return "its plan is ahead of its pace for the week"
		}
	}
	return ""
}

// urgent matches an item with the priority Urgent in the portfolio's ready list.
var urgent = regexp.MustCompile(`(?m)^(business|growth|other) Urgent `)

// urgentReady says whether the ready list names urgent work that can start. A list that
// cannot be read names none.
func urgentReady(ctx context.Context, checkout string) bool {
	ctx, cancel := context.WithTimeout(ctx, readyTime)
	defer cancel()
	command := exec.CommandContext(ctx, ".claude/scripts/board-flow-fields.sh", "--ready", "--limit", "0")
	command.Dir = checkout
	endWithChildren(command)
	list, err := command.Output()
	return err == nil && urgent.Match(list)
}

// countReady asks the portfolio's own list, from its checkout, how much can start, and
// returns what a run is told when the list is too short.
func countReady(ctx context.Context, checkout string) (int, string, string) {
	ctx, cancel := context.WithTimeout(ctx, readyTime)
	defer cancel()
	command := exec.CommandContext(ctx, ".claude/scripts/board-flow-fields.sh", "--ready", "--limit", "1")
	command.Dir = checkout
	endWithChildren(command)
	list, err := command.Output()
	found := startable.FindSubmatch(list)
	if err != nil || found == nil {
		return 0, "", "the Ready list could not be read"
	}
	count, err := strconv.Atoi(string(found[1]))
	if err != nil {
		return 0, "", "the Ready list could not be read"
	}
	if refill.Match(list) {
		return count, refillFirst, ""
	}
	if count == 0 {
		return 0, "", "nothing on the Ready list can start"
	}
	return count, "", ""
}

// sawCommand counts a command of the run that changes something on GitHub.
func (b *sendBack) sawCommand(command string) {
	if b != nil && shipping.MatchString(command) {
		b.mu.Lock()
		b.shipped++
		b.mu.Unlock()
	}
}

// sawClaude counts the commands in one of Claude Code's messages.
func (b *sendBack) sawClaude(line []byte) {
	if b == nil {
		return
	}
	var frame struct {
		Type    string
		Message struct {
			Content []struct {
				Type  string
				Input struct{ Command string }
			}
		}
	}
	if json.Unmarshal(line, &frame) != nil || frame.Type != "assistant" {
		return
	}
	for _, block := range frame.Message.Content {
		if block.Type == "tool_use" {
			b.sawCommand(block.Input.Command)
		}
	}
}

// guard runs a change of the record that the hook's decision reads.
func (b *sendBack) guard(change func()) {
	if b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
	}
	change()
}

// environment tells the hook where to ask.
func (b *sendBack) environment() []string {
	if b == nil {
		return nil
	}
	return []string{stopSocketVariable + "=" + b.socket}
}

// askStop is the stop hook. It prints the answer of the run's lane-state, or
// nothing, and the turn ends.
func askStop(question io.Reader, answer io.Writer) error {
	socket := os.Getenv(stopSocketVariable)
	if socket == "" {
		return nil
	}
	input, err := io.ReadAll(io.LimitReader(question, maxStopInput+1))
	if err != nil {
		return err
	}
	if len(input) > maxStopInput {
		return errors.New("the question is too long")
	}
	connection, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return err
	}
	defer func() { _ = connection.Close() }()
	_ = connection.SetDeadline(time.Now().Add(readyTime + 15*time.Second))
	if _, err := connection.Write(input); err != nil {
		return err
	}
	if err := connection.CloseWrite(); err != nil {
		return err
	}
	// Read all of it first, so a broken answer is none.
	output, err := io.ReadAll(io.LimitReader(connection, maxStopInput))
	if err != nil {
		return err
	}
	_, err = answer.Write(output)
	return err
}
