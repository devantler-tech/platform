package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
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
}

// Each app-server process belongs to one kagent turn. Record the request
// before forwarding it so its reply and notifications can arrive in any order.
type codexInvocation struct {
	checkout string
	mu       sync.Mutex
	threadID string
	startID  string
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
			routed, err := codexCheckoutRequest(request, frame.Params, i.checkout)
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
		}
		if _, err := out.Write(append(request, '\n')); err != nil {
			return err
		}
	}
	return frames.Err()
}

// Kagent passes its workspace root explicitly. Use the same checkout for both
// the app-server process and the native thread so Codex loads its AGENTS.md.
func codexCheckoutRequest(request, paramsJSON []byte, checkout string) ([]byte, error) {
	var params map[string]json.RawMessage
	if err := json.Unmarshal(paramsJSON, &params); err != nil || params == nil {
		return nil, errors.New("invalid app-server thread parameters")
	}
	params["cwd"], _ = json.Marshal(checkout)
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(request, &frame); err != nil {
		return nil, errors.New("invalid app-server thread request")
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
	command := exec.CommandContext(ctx, args[0], args[1:]...)
	command.Dir = checkout
	command.WaitDelay = time.Second
	command.Env = append(os.Environ(), "LANE_MEMORY_DIR="+workspace)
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
	invocation := &codexInvocation{checkout: checkout}
	if stdin == nil {
		_ = input.Close()
	} else {
		go func() {
			err := invocation.send(stdin, input)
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
	terminal, success, readErr := readCodex(stream, stdout, invocation, func() { _ = input.Close() }, record)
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
	return terminal, success, errors.Join(readErr, waitErr)
}

func codexFrames(in io.Reader) *bufio.Scanner {
	frames := bufio.NewScanner(in)
	frames.Buffer(make([]byte, 64<<10), 16<<20)
	return frames
}

func readCodex(in io.Reader, out io.Writer, invocation *codexInvocation, stop func(), record *runRecord) ([]byte, bool, error) {
	var acknowledgedTurn string
	var completed codexTurn
	var terminal []byte
	frames := codexFrames(in)
	for frames.Scan() {
		var frame codexFrame
		if err := json.Unmarshal(frames.Bytes(), &frame); err != nil {
			return nil, false, errors.New("invalid app-server frame")
		}
		rootThread, startID := invocation.identity()
		if frame.Method == "" && startID != "" && string(frame.ID) == startID && len(frame.Result) != 0 {
			var result struct{ Turn codexTurn }
			if err := json.Unmarshal(frame.Result, &result); err != nil || result.Turn.ID == "" || acknowledgedTurn != "" {
				return nil, false, errors.New("invalid app-server turn response")
			}
			acknowledgedTurn = result.Turn.ID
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
					Type string
					Text string
				}
			}
			if err := json.Unmarshal(frame.Params, &params); err != nil {
				return nil, false, errors.New("invalid app-server notification")
			}
			// For the record: the threads the run spawned, and the root's last message.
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
	return terminal, completed.Status == "completed", nil
}
