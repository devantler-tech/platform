package lane

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// The test binary stands in for lane-state when LANE_TEST_HELPER names a part.
func TestMain(m *testing.M) {
	if part := os.Getenv("LANE_TEST_HELPER"); part != "" {
		os.Exit(fakeLaneState(part, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeLaneState plays lane-state's side: --resolve-binding, or a --session that
// records what it was asked in LANE_TEST_RECORD.
func fakeLaneState(part string, args []string) int {
	record := func(line string) {
		file, err := os.OpenFile(os.Getenv("LANE_TEST_RECORD"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err == nil {
			_, _ = fmt.Fprintln(file, line)
			_ = file.Close()
		}
	}
	record("args " + strings.Join(args, " "))
	switch part {
	case "resolve":
		record("identity " + os.Getenv("OTEL_RESOURCE_ATTRIBUTES"))
		fmt.Println(os.Getenv("LANE_TEST_BINDING"))
		return 0
	case "resolve-fail":
		fmt.Fprintln(os.Stderr, "lane-state: compiled agent has no role store binding")
		return 1
	case "refuse":
		fmt.Fprintln(os.Stderr, "lane-state: take state lease: store unreachable")
		return 1
	case "wait":
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM)
		fmt.Fprintln(os.Stderr, "lane-state: waiting for the role's memory")
		<-stop
		record("terminated")
		return 1
	}
	if identity := os.Getenv("OTEL_RESOURCE_ATTRIBUTES"); part == "session" && identity != "" {
		record("identity " + identity)
		record("session " + os.Getenv(sessionVariable))
	}
	fmt.Println(os.Getenv("LANE_TEST_WORKSPACE"))
	if part == "lose" {
		return 1
	}
	command, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		record("no command")
		return 1
	}
	record(strings.TrimSpace(command))
	switch {
	case part == "wrong-acknowledgment":
		fmt.Println("saved")
	case command == "save\n":
		fmt.Println("saved")
	case command == "release\n", strings.HasPrefix(command, "release "):
		fmt.Println("released")
	}
	if part == "fail-after-acknowledgment" {
		return 1
	}
	return 0
}

// helper makes the test binary lane-state for this test and returns its record.
func helper(t *testing.T, part string) (command, record string) {
	t.Helper()
	record = filepath.Join(t.TempDir(), "record")
	t.Setenv("LANE_TEST_HELPER", part)
	t.Setenv("LANE_TEST_RECORD", record)
	t.Setenv("LANE_TEST_WORKSPACE", t.TempDir())
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return executable, record
}

func recorded(t *testing.T, record string) []string {
	t.Helper()
	content, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
}

func TestASessionHandsOverTheWorkspaceAndSavesWhenAsked(t *testing.T) {
	command, record := helper(t, "session")
	session, err := openSession(context.Background(), nil, command, "http://store:8080", "--session")
	if err != nil {
		t.Fatal(err)
	}
	if session.folder() != os.Getenv("LANE_TEST_WORKSPACE") {
		t.Fatalf("got workspace %q, want lane-state's", session.folder())
	}
	if err := session.end(true, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(recorded(t, record), "|"); got != "args http://store:8080 --session|save" {
		t.Fatalf("lane-state saw %q", got)
	}
}

func TestASessionReleasesWhenAsked(t *testing.T) {
	command, record := helper(t, "session")
	session, err := openSession(context.Background(), nil, command, "--session")
	if err != nil {
		t.Fatal(err)
	}
	if err := session.end(false, ""); err != nil {
		t.Fatal(err)
	}
	if got := recorded(t, record); got[len(got)-1] != "release" {
		t.Fatalf("lane-state saw %q", got)
	}
}

// Only an acknowledgment of what was asked and an exit status of 0 prove it was done.
func TestASessionTrustsOnlyTheRightAcknowledgmentAndExit(t *testing.T) {
	for _, part := range []string{"wrong-acknowledgment", "fail-after-acknowledgment"} {
		t.Run(part, func(t *testing.T) {
			command, _ := helper(t, part)
			session, err := openSession(context.Background(), nil, command, "--session")
			if err != nil {
				t.Fatal(err)
			}
			if err := session.end(false, ""); err == nil {
				t.Fatal("an unproven release passed")
			}
		})
	}
}

func TestASessionThatNeverHeldTheMemoryFails(t *testing.T) {
	command, _ := helper(t, "refuse")
	if _, err := openSession(context.Background(), nil, command, "--session"); err == nil {
		t.Fatal("a refused session opened")
	}
}

// lane-state ends at once when it loses the lease; the session reports it.
func TestASessionReportsALostLease(t *testing.T) {
	command, _ := helper(t, "lose")
	session, err := openSession(context.Background(), nil, command, "--session")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.lost():
	case <-time.After(5 * time.Second):
		t.Fatal("the session hid that lane-state ended")
	}
	if err := session.end(true, ""); err == nil {
		t.Fatal("a lost session saved")
	}
}

// lane-state exits once it has done what it was asked. That is no loss, and must not stop a turn
// that is still passing on its last events.
func TestASessionsAskedEndIsNoLoss(t *testing.T) {
	command, _ := helper(t, "session")
	session, err := openSession(context.Background(), nil, command, "--session")
	if err != nil {
		t.Fatal(err)
	}
	if err := session.end(true, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.lost():
		t.Fatal("the end the turn asked for was reported as a lost lease")
	default:
	}
}

// A turn that stops while lane-state waits for the lease lets lane-state give it up.
func TestASessionStopsWaitingWithItsTurn(t *testing.T) {
	command, record := helper(t, "wait")
	ctx, cancel := context.WithCancel(context.Background())
	opened := make(chan error, 1)
	go func() {
		_, err := openSession(ctx, nil, command, "--session")
		opened <- err
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-opened:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want the turn's end", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the session kept waiting after its turn ended")
	}
	if got := recorded(t, record); got[len(got)-1] != "terminated" {
		t.Fatalf("lane-state was not asked to stop: %q", got)
	}
}

func skills(t *testing.T, role, content string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "skills")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if role != "" {
		if err := os.Mkdir(filepath.Join(root, role), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, role, "SKILL.md"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const roleSkill = "---\nname: agentic-engineer\ndescription: The portfolio's engineer.\n---\n\n# Agentic Engineer\n\nOperate, then advance.\n"

// Bind is what the image's harness calls. Without bindings it must not start
// lane-state, which the test machine does not have.
func TestAnAgentWithoutBindingsKeepsItsHarness(t *testing.T) {
	t.Setenv(bindingsVariable, "")
	if err := os.Unsetenv(bindingsVariable); err != nil {
		t.Fatal(err)
	}
	role, err := Bind(context.Background(), "agentic-engineer/claude-api", "")
	if err != nil || role != nil {
		t.Fatalf("role=%v err=%v, want no role and no error", role, err)
	}
}

func TestABoundAgentRunsAsItsRole(t *testing.T) {
	command, record := helper(t, "resolve")
	t.Setenv(bindingsVariable, `[]`)
	t.Setenv("LANE_TEST_BINDING", "agentic-engineer http://lane-store.agentic-engineer:8080")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "gen_ai.main_agent.id=other%2Fagent,service.name=x")
	role, err := bind(context.Background(), command, "agentic-engineer/claude-api", skills(t, "agentic-engineer", roleSkill))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(recorded(t, record), "|"); got != "args --resolve-binding|identity gen_ai.main_agent.id=agentic-engineer%2Fclaude-api" {
		t.Fatalf("the resolver saw %q, want this Agent's identity alone", got)
	}
	if role.agent != "agentic-engineer/claude-api" {
		t.Fatalf("the role keeps the identity %q, want its Agent's", role.agent)
	}
	if got, want := role.Instruct("Run the schedule."), "# Agentic Engineer\n\nOperate, then advance.\n\nRun the schedule."; got != want {
		t.Fatalf("got instructions %q, want %q", got, want)
	}
	if got, want := role.Instruct(""), "# Agentic Engineer\n\nOperate, then advance."; got != want {
		t.Fatalf("got instructions %q, want %q", got, want)
	}
}

func TestABindingThatCannotBeHonouredStopsTheHarness(t *testing.T) {
	for name, c := range map[string]struct{ part, binding, agent, role string }{
		"no binding":     {part: "resolve-fail", agent: "agentic-engineer/claude-api", role: "agentic-engineer"},
		"a sign-in":      {part: "resolve", binding: "agentic-engineer http://store:8080 http://sign-in:8080", agent: "agentic-engineer/claude-api", role: "agentic-engineer"},
		"no store":       {part: "resolve", binding: "agentic-engineer", agent: "agentic-engineer/claude-api", role: "agentic-engineer"},
		"no identity":    {part: "resolve", binding: "agentic-engineer http://store:8080", role: "agentic-engineer"},
		"no role skill":  {part: "resolve", binding: "agentic-engineer http://store:8080", agent: "agentic-engineer/claude-api", role: "agent-improver"},
		"an empty skill": {part: "resolve", binding: "agent-improver http://store:8080", agent: "agentic-engineer/claude-api", role: "agent-improver"},
		"an empty skill ending in its front matter": {part: "resolve", binding: "agent-improver http://store:8080", agent: "agentic-engineer/claude-api", role: "agent-improver"},
		"a skill path": {part: "resolve", binding: "../skills/agentic-engineer http://store:8080", agent: "agentic-engineer/claude-api", role: "agentic-engineer"},
	} {
		t.Run(name, func(t *testing.T) {
			command, _ := helper(t, c.part)
			t.Setenv(bindingsVariable, `[]`)
			t.Setenv("LANE_TEST_BINDING", c.binding)
			content := roleSkill
			switch name {
			case "an empty skill":
				content = "---\nname: agent-improver\n---\n"
			case "an empty skill ending in its front matter":
				content = "---\nname: agent-improver\n---"
			}
			role, err := bind(context.Background(), command, c.agent, skills(t, c.role, content))
			if err == nil {
				t.Fatalf("got role %v, want a refusal", role)
			}
			if name == "a sign-in" && !strings.Contains(err.Error(), "sign-in") {
				t.Fatalf("got %v, want the sign-in named as the reason", err)
			}
		})
	}
}

// The image's lane: Wrap opens lane-state's session at the role's store, as
// the Agent, whose identity the session's report names.
func TestABoundRoleHoldsItsStoreAroundEachTurn(t *testing.T) {
	for name, c := range map[string]struct {
		ending a2a.Event
		want   string
	}{
		"a completed turn": {status(a2a.TaskStateCompleted), "save"},
		"a refused turn":   {failedWith(creditRefusal), "release credit-or-spend-limit"},
	} {
		t.Run(name, func(t *testing.T) { holdsItsStore(t, c.ending, c.want) })
	}
}

func holdsItsStore(t *testing.T, ending a2a.Event, want string) {
	command, record := helper(t, "session")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "gen_ai.main_agent.id=other%2Fagent,service.name=x")
	t.Setenv(sessionVariable, "inherited")
	role := &Role{origin: "http://lane-store.agentic-engineer:8080", command: command, agent: "agentic-engineer/claude-api"}
	j := &journal{}
	harness := &fakeHarness{journal: j, turn: scripted(ending)}
	lane := role.Wrap(harness, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, err := range lane.Execute(context.Background(), &a2asrv.ExecutorContext{TaskID: "task", ContextID: "context"}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(recorded(t, record), "|"); got != "args http://lane-store.agentic-engineer:8080 --session|identity gen_ai.main_agent.id=agentic-engineer%2Fclaude-api|session context|"+want {
		t.Fatalf("lane-state saw %q", got)
	}
	if got := j.list(); len(got) != 1 || got[0] != "harness sees "+os.Getenv("LANE_TEST_WORKSPACE") {
		t.Fatalf("the harness saw %q, want the session's workspace", got)
	}
}

// kagent's ADK reads {name} in an instruction as session state and fails the
// turn when the state has no such key. The role's text reaches the model as written.
func TestARoleIsInstructedAsWritten(t *testing.T) {
	command, _ := helper(t, "resolve")
	t.Setenv(bindingsVariable, `[]`)
	t.Setenv("LANE_TEST_BINDING", "agentic-engineer http://store:8080")
	skill := "---\nname: agentic-engineer\n---\nComment on {owner}/{repo}, {{run}}, {artifact.notes} and {app:cursor?}; keep ${HOME}, ${{ github.sha }} and \\{literal}.\n"
	role, err := bind(context.Background(), command, "agentic-engineer/claude-api", skills(t, "agentic-engineer", skill))
	if err != nil {
		t.Fatal(err)
	}
	got := role.Instruct("Run {schedule}.")
	want := "Comment on \\{owner}/\\{repo}, \\{{run}}, \\{artifact.notes} and \\{app:cursor?}; keep ${HOME}, ${{ github.sha }} and \\{literal}.\n\nRun {schedule}."
	if got != want {
		t.Fatalf("got %q,\nwant %q", got, want)
	}
}
