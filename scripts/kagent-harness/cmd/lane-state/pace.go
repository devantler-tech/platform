package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The wrappers pass both on, and only for a scheduled run of a role that is
// paced. Without a lead, every run starts as it always did.
const (
	// paceLeadVariable is how long before its reset a week is to be used up.
	paceLeadVariable = "LANE_PACE_LEAD"
	// paceReserveVariable is the share of the week, in percent, that the paced runs
	// leave free for other work on the same plan until the lead before its reset, or until
	// reserveEnds before it if the lead is longer.
	// Without it they may use it all.
	paceReserveVariable = "LANE_PACE_RESERVE"
	// paceFastVariable is how many percent of the week a Codex run must be behind its line
	// to ask for the model's fast tier, which is quicker and uses more of the plan. Every
	// other run, also one whose limit cannot be read, gets the ordinary tier.
	paceFastVariable = "LANE_PACE_FAST"
	// paceSlackVariable is how many percent of the week a run may be ahead of its line at
	// the week's start and still work. It shrinks evenly to nothing at the line's end, so
	// the week still cannot run out early. Without it no run may be ahead.
	paceSlackVariable = "LANE_PACE_SLACK"
	// paceLimitsVariable is what Claude Code said about the plan's limits right
	// before the run: one rate_limit_info on each line.
	paceLimitsVariable = "LANE_PACE_LIMITS"
)

const week = 7 * 24 * time.Hour

// reserveEnds is when the reserve is given up at the latest: what it still holds then
// would be lost at the reset. A lead can be days long, and other work on the plan must
// not go without for that long.
const reserveEnds = 6 * time.Hour

// Codex answers the question about its limits within seconds. One that never
// comes must not hold up the run. The time also covers a refresh of the sign-in, which
// must not be cut off.
var limitsTime = time.Minute

// weekly is the plan's limit for a week: Claude Code gives it that name, Codex
// gives its length.
func (l *usageLimits) weekly() (usageWindow, bool) {
	if w, ok := l.windows["seven_day"]; ok {
		return w, true
	}
	for _, w := range l.windows {
		if time.Duration(w.Minutes)*time.Minute == week {
			return w, true
		}
	}
	return usageWindow{}, false
}

// paceOf compares the used share of the week with a straight line that starts
// at the week's start and reaches everything but the reserve lead before its
// reset, and everything in the last hours (reserveEnds). A run may be ahead of that
// line by the slack that is left. The reset is the one the provider names now, so one that comes early
// moves the line. A limit that is missing or cannot be right never holds a run back.
// room is how far the use is below the line, and zero when that is not known.
func paceOf(limits *usageLimits, now time.Time, p pace) (ahead bool, room float64, fact string) {
	w, ok := limits.weekly()
	left := w.Resets.Sub(now)
	if !ok || left <= 0 || left > week || w.Used > 100 {
		return false, 0, "Pace: the week's limit could not be read, so the run works"
	}
	passed := min(1, float64(week-left)/float64(week-p.lead))
	line, slack := (100-p.reserve)*passed, p.slack*(1-passed)
	if left <= min(p.lead, reserveEnds) {
		line = 100 // What the reserve still holds would be lost at the reset.
	}
	ahead = w.Used > line+slack || w.Used >= 100
	decision := "the run works"
	if ahead {
		decision = "the run ends before any work"
	}
	return ahead, line - w.Used, fmt.Sprintf("Pace: %.1f%% of the week's limit used, %.1f%% planned by now and %.1f points of slack, so %s", w.Used, line, slack, decision)
}

// pace is how a lane spreads its week.
type pace struct {
	lead           time.Duration
	reserve, slack float64
}

// paceSetting reads the lane's pace. A lane without one gives an error too.
func paceSetting() (p pace, err error) {
	if p.lead, err = time.ParseDuration(os.Getenv(paceLeadVariable)); err != nil {
		return pace{}, err
	}
	for variable, value := range map[string]*float64{paceReserveVariable: &p.reserve, paceSlackVariable: &p.slack} {
		if share := os.Getenv(variable); share != "" {
			if *value, err = strconv.ParseFloat(share, 64); err != nil {
				return pace{}, err
			}
		}
		if !(*value >= 0 && *value < 100) {
			return pace{}, errors.New("the lane's pace is not valid")
		}
	}
	if p.lead < 0 || p.lead >= week {
		return pace{}, errors.New("the lane's pace is not valid")
	}
	return p, nil
}

// checkPace decides whether this run ends early, before it takes its role's
// memory or a model turn. It ends only when nothing is broken either.
func checkPace(ctx context.Context, codex bool, args []string, record *runRecord) bool {
	if os.Getenv(paceLeadVariable) == "" {
		return false
	}
	setting, err := paceSetting()
	if err != nil {
		record.Facts = append(record.Facts, "Pace: the lane's setting is not valid, so the run works")
		return false
	}
	if codex {
		askCodexLimits(ctx, args, &record.limits)
	} else {
		for info := range strings.Lines(os.Getenv(paceLimitsVariable)) {
			record.limits.readClaude(json.RawMessage(info))
		}
	}
	ahead, room, fact := paceOf(&record.limits, time.Now(), setting)
	record.Facts = append(record.Facts, fact)
	if !ahead {
		if codex {
			record.chooseTier(room)
		}
		return false
	}
	if trouble := findTrouble(ctx, os.Getenv("LANE_CODEX_CHECKOUT")); trouble != "" {
		record.Facts = append(record.Facts, "Pace: "+trouble+", so the run works after all")
		return false
	}
	return true
}

// chooseTier takes the fast tier for a run that is far enough behind its line.
func (r *runRecord) chooseTier(room float64) {
	setting := os.Getenv(paceFastVariable)
	if setting == "" {
		return
	}
	least, err := strconv.ParseFloat(setting, 64)
	if err != nil || !(least > 0 && least < 100) {
		r.Facts = append(r.Facts, "Speed: the ordinary tier, because the lane's setting is not valid")
		return
	}
	r.fast = room >= least
	if r.fast {
		r.Facts = append(r.Facts, "Speed: the fast tier, because the week is far enough behind its pace")
	} else {
		r.Facts = append(r.Facts, "Speed: the ordinary tier")
	}
}

// endWithChildren makes a check's cancellation end the programs it started too.
func endWithChildren(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
	command.WaitDelay = 5 * time.Second
}

// healthTime bounds the checks below. Reading every repository takes about a
// minute.
var healthTime = 5 * time.Minute

// findTrouble says why a run that is ahead of its pace must work all the same,
// or nothing when both checks prove that nothing is broken. They are the
// portfolio's own, from its checkout, which is the working directory unless
// one is named. The checks also fail when they cannot tell. Urgent work that can
// start counts like something broken.
func findTrouble(ctx context.Context, checkout string) string {
	ctx, cancel := context.WithTimeout(ctx, healthTime)
	defer cancel()
	checks := []struct{ subject, script, args string }{
		{"the platform", "platform-live-health.sh", ""},
		{"the main branches", "main-head-rung0-probe.sh", "--org devantler-tech"},
	}
	results := make([]chan error, len(checks))
	for i, check := range checks {
		results[i] = make(chan error, 1)
		go func() {
			command := exec.CommandContext(ctx, ".claude/scripts/"+check.script, strings.Fields(check.args)...)
			command.Dir = checkout
			endWithChildren(command)
			results[i] <- command.Run()
		}()
	}
	pressing := make(chan bool, 1)
	go func() { pressing <- urgentReady(ctx, checkout) }()
	var trouble []string
	for i, check := range checks {
		err := <-results[i]
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 1 {
			trouble = append(trouble, "something is broken on "+check.subject)
		} else if err != nil {
			trouble = append(trouble, "the check of "+check.subject+" could not tell")
		}
	}
	if <-pressing {
		trouble = append(trouble, "urgent work can start")
	}
	return strings.Join(trouble, " and ")
}

// askCodexLimits asks an app-server of its own, which starts no thread and
// calls no model. Without an answer the limits stay unknown.
func askCodexLimits(ctx context.Context, args []string, limits *usageLimits) {
	ctx, cancel := context.WithTimeout(ctx, limitsTime)
	defer cancel()
	command := exec.CommandContext(ctx, args[0], args[1:]...)
	command.WaitDelay = time.Second
	input, err := command.StdinPipe()
	if err != nil {
		return
	}
	stream, writer := io.Pipe()
	command.Stdout = writer
	if command.Start() != nil {
		return
	}
	waited := make(chan struct{})
	go func() {
		_ = command.Wait()
		_ = writer.Close()
		close(waited)
	}()
	defer func() {
		// It ends by itself once its input does, and has then saved a sign-in
		// it refreshed. The time limit covers one that does not.
		_ = input.Close()
		go func() { _, _ = io.Copy(io.Discard, stream) }()
		<-waited
	}()
	if _, err := io.WriteString(input, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"lane-state","version":"1"}}}`+"\n"+
		`{"jsonrpc":"2.0","method":"initialized","params":{}}`+"\n"+`{"jsonrpc":"2.0","id":2,"method":"account/rateLimits/read"}`+"\n"); err != nil {
		return
	}
	for frames := codexFrames(stream); frames.Scan(); {
		var frame codexFrame
		if json.Unmarshal(frames.Bytes(), &frame) != nil {
			return
		}
		if frame.Method == "" && string(frame.ID) == "2" {
			limits.readCodex(frame.Result)
			return
		}
	}
}

// endAhead answers kagent's driver in the harness's place, as a turn that
// completed with one message. It returns the last frame, which run passes on
// once the run's record is saved.
func endAhead(codex bool, stdin io.Reader, stdout io.Writer, record *runRecord) ([]byte, error) {
	record.Final = record.Facts[len(record.Facts)-1] + ". A later run of the schedule decides again."
	record.paced = true
	if codex {
		record.Harness = harnessCodex
		return endCodexTurn(stdin, stdout, record.Final)
	}
	record.Harness = harnessClaude
	session := newUUID()
	for _, frame := range []map[string]any{
		{"type": "system", "subtype": "init", "session_id": session},
		{"type": "assistant", "session_id": session, "parent_tool_use_id": nil, "message": map[string]any{
			"role": "assistant", "model": "<synthetic>", "content": []map[string]string{{"type": "text", "text": record.Final}},
		}},
	} {
		if err := writeFrame(stdout, frame); err != nil {
			return nil, err
		}
	}
	last, err := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": record.Final, "session_id": session})
	return append(last, '\n'), err
}

func endCodexTurn(stdin io.Reader, stdout io.Writer, text string) ([]byte, error) {
	if stdin == nil {
		return nil, errors.New("app-server got no requests")
	}
	thread, turn := newUUID(), newUUID()
	for frames := codexFrames(stdin); ; {
		if !frames.Scan() {
			return nil, errors.Join(errors.New("app-server got no turn start"), frames.Err())
		}
		var request codexFrame
		if err := json.Unmarshal(frames.Bytes(), &request); err != nil {
			return nil, errors.New("invalid app-server request")
		}
		if len(request.ID) == 0 {
			continue
		}
		var result any = struct{}{}
		switch request.Method {
		case "thread/start", "thread/resume":
			var resumed struct{ ThreadID string }
			if json.Unmarshal(request.Params, &resumed) == nil && resumed.ThreadID != "" {
				thread = resumed.ThreadID
			}
			result = map[string]any{"thread": map[string]string{"id": thread}}
		case "turn/start":
			result = map[string]any{"turn": map[string]string{"id": turn}}
		}
		if err := writeFrame(stdout, map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}); err != nil {
			return nil, err
		}
		if request.Method != "turn/start" {
			continue
		}
		if err := writeFrame(stdout, map[string]any{"jsonrpc": "2.0", "method": "item/agentMessage/delta", "params": map[string]string{
			"threadId": thread, "turnId": turn, "itemId": "lane-pace", "delta": text,
		}}); err != nil {
			return nil, err
		}
		last, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "turn/completed", "params": map[string]any{
			"threadId": thread, "turn": map[string]string{"id": turn, "status": "completed"},
		}})
		return append(last, '\n'), err
	}
}

func writeFrame(out io.Writer, frame any) error {
	data, err := json.Marshal(frame)
	if err == nil {
		_, err = out.Write(append(data, '\n'))
	}
	return err
}

func newUUID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}
