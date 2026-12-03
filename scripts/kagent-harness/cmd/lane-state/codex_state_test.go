package main

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

const emitNativeCompletion = `
IFS= read -r request
printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"thread":{"id":"root"}}}' \
  '{"jsonrpc":"2.0","id":3,"result":{"turn":{"id":"main"}}}' \
  '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"child","turn":{"id":"fork","status":"completed"}}}' \
  '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"completed"}}}'
`
const nativeStart = `{"jsonrpc":"2.0","id":3,"method":"turn/start","params":{"threadId":"root","input":[]}}` + "\n"

func TestCodexBuffersRootCompletionBeforeArbitraryStartAcknowledgment(t *testing.T) {
	store := newTestStore(t)
	var output bytes.Buffer
	const script = `
		IFS= read -r request
		printf changed >"$LANE_MEMORY_DIR/cursor"
		printf '%s\n' '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"completed"}}}' \
		  '{"jsonrpc":"2.0","id":"start-73","result":{"turn":{"id":"main"}}}'
	`
	client := strings.NewReader(`{"jsonrpc":"2.0","id":"start-73","method":"turn/start","params":{"threadId":"root","input":[]}}` + "\n")
	args := []string{"--codex-stdio", "sh", "-ec", script}
	if err := run(t.Context(), store.url, args, client, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSpace(output.String()), "\n"); len(got) != 2 ||
		!strings.Contains(got[0], `"id":"start-73"`) || !strings.Contains(got[1], `"status":"completed"`) {
		t.Fatalf("the terminal frame did not follow its acknowledgment: %q", output.String())
	}
	if store.writes != 1 || store.releases != 1 {
		t.Fatalf("got %d writes and %d releases, want 1 of each", store.writes, store.releases)
	}
}

func TestCodexUsesSharedStateAcrossProcesses(t *testing.T) {
	store := newTestStore(t)
	for _, script := range []string{
		`test ! -e "$LANE_MEMORY_DIR/cursor"; printf first >"$LANE_MEMORY_DIR/cursor"`,
		`test "$(cat "$LANE_MEMORY_DIR/cursor")" = first; printf second >"$LANE_MEMORY_DIR/cursor"`,
		`test "$(cat "$LANE_MEMORY_DIR/cursor")" = second`,
	} {
		var output bytes.Buffer
		args := []string{"--codex-stdio", "sh", "-ec", script + "\n" + emitNativeCompletion}
		if err := run(t.Context(), store.url, args, strings.NewReader(nativeStart), &output, io.Discard); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(output.String(), `"threadId":"root","turn":{"id":"main","status":"completed"}`) {
			t.Fatal("native terminal success was lost")
		}
	}
	if store.writes != 2 || store.releases != 3 {
		t.Fatalf("got %d writes and %d releases, want 2 writes and 3 releases", store.writes, store.releases)
	}
}

func TestCodexStateWriteFailureWithholdsOnlyRootCompletion(t *testing.T) {
	store := newTestStore(t)
	store.failWrite = true
	var output bytes.Buffer
	args := []string{"--codex-stdio", "sh", "-ec", `printf change >"$LANE_MEMORY_DIR/cursor"` + "\n" + emitNativeCompletion}
	err := run(t.Context(), store.url, args, strings.NewReader(nativeStart), &output, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "save state") {
		t.Fatalf("got %v, want the save failure", err)
	}
	if strings.Contains(output.String(), `"threadId":"root","turn":{"id":"main","status":"completed"}`) ||
		!strings.Contains(output.String(), `"threadId":"child","turn":{"id":"fork","status":"completed"}`) {
		t.Fatalf("state failure mishandled the parent or child frame: %q", output.String())
	}
	if store.releases != 0 || !store.endless {
		t.Fatal("state failure did not preserve the save fence")
	}
}
