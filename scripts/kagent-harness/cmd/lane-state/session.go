package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// refusalClass is the class of a provider's refusal the native harness may name
// when it releases: a fixed name such as credit-or-spend-limit, never the
// provider's own words.
var refusalClass = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// runSession is the turn of kagent's native ADK harness, which runs the model in
// its own process and starts lane-state as `lane-state <origin> --session` for
// each A2A turn. It holds no child process: it hands the restored workspace to
// that harness and waits for it to end the turn.
//
//   - lane-state prints the workspace on one line once the lease is held and the
//     role's memory restored, and keeps renewing the lease.
//   - The harness writes `save` after a completed turn, and `release` after any
//     other. A turn the model provider refused is released with the refusal's
//     class: `release credit-or-spend-limit`. lane-state saves the workspace if
//     it changed (save only), releases the lease, saves the run's report,
//     acknowledges with `saved` or `released` and exits 0.
//   - Closed input or any other line releases without saving and exits 1.
//   - A lost lease ends the session at once with exit 1 and no acknowledgment,
//     before the harness asked: the harness then stops the turn.
//
// An exit status of 0 is the only proof that what was asked was done.
// A session's record is its report alone: kagent keeps its native harness's
// turns itself.
func runSession(ctx context.Context, _ []string, stdin io.Reader, stdout, _ io.Writer, workspace string, record *runRecord) ([]byte, bool, error) {
	record.Harness = harnessNative
	if _, err := fmt.Fprintln(stdout, workspace); err != nil {
		return nil, false, err
	}
	commands := make(chan string, 1)
	go func() {
		line, err := bufio.NewReader(stdin).ReadString('\n')
		if err != nil {
			line = ""
		}
		commands <- line
	}()
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case command := <-commands:
		switch command {
		case "save\n":
			return []byte("saved\n"), true, nil
		case "release\n":
			return []byte("released\n"), false, nil
		}
		if rest, ok := strings.CutPrefix(command, "release "); ok {
			if class := strings.TrimSuffix(rest, "\n"); refusalClass.MatchString(class) {
				record.Facts = append(record.Facts, "Refusal: "+class)
				return []byte("released\n"), false, nil
			}
		}
		return nil, false, errors.New("the harness ended the session without save or release")
	}
}
