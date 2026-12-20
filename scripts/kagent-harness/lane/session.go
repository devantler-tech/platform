package lane

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// stopTime bounds how long lane-state may take to give up a lease it waits
// for or holds once asked to stop. Its own release takes at most 30 seconds.
const stopTime = 45 * time.Second

// session is lane-state's --session mode, seen from the harness: lane-state
// prints the restored memory's folder once it holds the lease, then waits for
// `save` or `release`, saves the run's report, acknowledges with `saved` or
// `released`, and exits 0. A release names the class of the provider's refusal
// that ended the turn, if one did: `release credit-or-spend-limit`. lane-state
// exits at once, without either, when it loses the lease.
type session struct {
	process  *exec.Cmd
	commands *os.File
	output   *os.File
	replies  *bufio.Reader
	exited   chan struct{}
	exit     error
	memory   string
	// asked is set before the turn asks lane-state to end, and gone is closed
	// when lane-state ended unasked, which only a lost lease makes it do.
	asked atomic.Bool
	gone  chan struct{}
}

// openSession starts lane-state with the environment env, or this process's
// when env is nil, and waits until it holds the role's memory. When ctx ends
// first, lane-state is stopped, which gives up the lease.
func openSession(ctx context.Context, env []string, command string, args ...string) (*session, error) {
	commandsRead, commands, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	output, outputWrite, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(err, commandsRead.Close(), commands.Close())
	}
	process := exec.Command(command, args...)
	process.Env = env
	// lane-state's notices, such as a wait for the lease, go to the harness's log.
	process.Stdin, process.Stdout, process.Stderr = commandsRead, outputWrite, os.Stderr
	startErr := process.Start()
	// The child holds its own ends now; without these closed, its exit would not
	// end a read or a write here.
	err = errors.Join(startErr, commandsRead.Close(), outputWrite.Close())
	if startErr != nil {
		return nil, errors.Join(err, commands.Close(), output.Close())
	}
	s := &session{
		process: process, commands: commands, output: output,
		replies: bufio.NewReader(output), exited: make(chan struct{}), gone: make(chan struct{}),
	}
	go func() {
		s.exit = process.Wait()
		if !s.asked.Load() {
			close(s.gone)
		}
		close(s.exited)
	}()
	if err != nil {
		return nil, errors.Join(err, s.stop())
	}

	handedOver := make(chan string, 1)
	go func() {
		line, err := s.replies.ReadString('\n')
		if err != nil {
			line = ""
		}
		handedOver <- line
	}()
	select {
	case line := <-handedOver:
		memory := strings.TrimSuffix(line, "\n")
		if memory == "" {
			<-s.exited
			_ = s.close()
			return nil, fmt.Errorf("lane-state ended before it held the memory: %w", s.exitError())
		}
		if !filepath.IsAbs(memory) {
			return nil, errors.Join(fmt.Errorf("lane-state handed over %q, not a folder", memory), s.stop())
		}
		s.memory = memory
		return s, nil
	case <-ctx.Done():
		return nil, errors.Join(ctx.Err(), s.stop())
	}
}

func (s *session) folder() string        { return s.memory }
func (s *session) lost() <-chan struct{} { return s.gone }

func (s *session) end(save bool, refusal string) error {
	command, acknowledgment := "release\n", "released\n"
	switch {
	case save:
		command, acknowledgment = "save\n", "saved\n"
	case refusal != "":
		command = "release " + refusal + "\n"
	}
	s.asked.Store(true)
	// After a lost lease lane-state has exited: the write fails and the read
	// finds the end of its output, so neither waits.
	_, writeErr := io.WriteString(s.commands, command)
	reply, readErr := s.replies.ReadString('\n')
	<-s.exited
	closeErr := s.close()
	switch {
	case s.exit != nil:
		return fmt.Errorf("lane-state: %w", s.exit)
	case writeErr != nil:
		return fmt.Errorf("ask lane-state to %s: %w", strings.TrimSpace(command), writeErr)
	case readErr != nil:
		return fmt.Errorf("read lane-state's acknowledgment: %w", readErr)
	case reply != acknowledgment:
		return fmt.Errorf("lane-state acknowledged %q, not %q", strings.TrimSpace(reply), strings.TrimSpace(acknowledgment))
	}
	return closeErr
}

// stop asks lane-state to give up what it waits for or holds, as a signal to
// it does in the other harnesses, and kills it if it does not end in time.
func (s *session) stop() error {
	if err := s.process.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		_ = s.process.Process.Kill()
	}
	select {
	case <-s.exited:
	case <-time.After(stopTime):
		_ = s.process.Process.Kill()
		<-s.exited
	}
	return s.close()
}

func (s *session) close() error {
	return errors.Join(s.commands.Close(), s.output.Close())
}

func (s *session) exitError() error {
	if s.exit == nil {
		return errors.New("it exited 0 without a folder")
	}
	return s.exit
}
