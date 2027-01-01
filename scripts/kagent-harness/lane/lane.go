// Package lane runs an Agent of kagent's native harness as its bound role, with
// the role's memory held for each turn.
//
// The native harness is one long-lived process that serves every turn of a run,
// so lane-state cannot wrap it as it wraps Claude Code and Codex. Instead the
// image's harness is rebuilt from kagent's source with native-lane.patch, which
// hands its executor to Role.Wrap. For each turn, lane-state's --session mode
// takes the role store's lease and restores the memory; the turn's tools find
// it in LANE_MEMORY_DIR. A completed turn saves it, any other turn releases
// it, and both happen before the event that ends the turn reaches kagent, which
// may suspend the sandbox as soon as it has that event.
//
// The patch also hands kagent's Anthropic client the effort and the fallback
// model the harness names (model.go): kagent's ModelConfig has no field for
// either. And it tells the lane the model each Anthropic reply names, so the
// turn's transcript ends with a line on the models that served it.
//
// The package is copied into kagent's module at the image build (Dockerfile,
// native-lane stage), so it uses only the standard library and the A2A SDK
// kagent pins.
package lane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

const (
	// stateCommand is lane-state in the image, as the Claude and Codex wrappers call it.
	stateCommand = "/usr/local/bin/lane-state"
	// bindingsVariable holds the Agents' role store bindings. Its absence means
	// the Agent has no role, as in the other harness images.
	bindingsVariable = "LANE_MEMORY_STORE_BINDINGS"
	// memoryVariable names the folder of the role's memory for the turn's tools.
	memoryVariable = "LANE_MEMORY_DIR"
	// identityAttributes carries the compiled Agent identity lane-state selects
	// a binding with and names in a run's report; the native harness does not
	// stamp it on its own process.
	identityAttributes = "OTEL_RESOURCE_ATTRIBUTES"
	// sessionVariable tells lane-state which kagent session the turn belongs to.
	sessionVariable = "LANE_KAGENT_SESSION"
)

// Role is an Agent's bound role: its instructions and the store of its memory.
// A nil Role leaves the Agent as kagent built it.
type Role struct {
	instructions string
	origin       string
	command      string
	// agent is the Agent's compiled identity.
	agent string
}

// identified is this process's environment with the Agent's compiled identity and
// the turn's kagent session in place of any other.
func identified(agentID, session string) []string {
	return append(slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, identityAttributes+"=") || strings.HasPrefix(entry, sessionVariable+"=")
	}), identityAttributes+"=gen_ai.main_agent.id="+url.PathEscape(agentID), sessionVariable+"="+session)
}

// Bind resolves the role of the Agent with the compiled identity agentID from
// LANE_MEMORY_STORE_BINDINGS, and reads the role's instructions from its skill
// under skillsDirectory, where kagent put the Agent's plugin skills. It returns
// nil when no bindings are configured, and an error when a configured binding
// cannot be honoured: an Agent must not run as no role, or without its memory.
func Bind(ctx context.Context, agentID, skillsDirectory string) (*Role, error) {
	return bind(ctx, stateCommand, agentID, skillsDirectory)
}

func bind(ctx context.Context, command, agentID, skillsDirectory string) (*Role, error) {
	if _, bound := os.LookupEnv(bindingsVariable); !bound {
		return nil, nil
	}
	if agentID == "" {
		return nil, errors.New("the Agent has no compiled identity to bind")
	}
	// lane-state owns the binding rules; it reads the identity as the Claude and
	// Codex adapters stamp it on their child, and only this Agent's.
	resolver := exec.CommandContext(ctx, command, "--resolve-binding")
	resolver.Env = identified(agentID, "")
	resolver.Stderr = os.Stderr
	output, err := resolver.Output()
	if err != nil {
		return nil, fmt.Errorf("resolve the role store binding: %w", err)
	}
	fields := strings.Fields(string(output))
	switch {
	case len(fields) == 3:
		return nil, errors.New("the binding names a sign-in, which no native harness turn uses")
	case len(fields) != 2:
		return nil, errors.New("the role store binding did not resolve to a role and a store")
	}
	role, origin := fields[0], fields[1]
	if role != filepath.Base(role) || role == "." || role == ".." {
		return nil, fmt.Errorf("the role %q is not a skill name", role)
	}
	if skillsDirectory == "" {
		return nil, errors.New("the Agent loaded no plugin skills, so not its role's")
	}
	skill, err := os.ReadFile(filepath.Join(skillsDirectory, role, "SKILL.md"))
	if err != nil {
		return nil, fmt.Errorf("read the %s role's skill: %w", role, err)
	}
	instructions := literal(skillBody(string(skill)))
	if instructions == "" {
		return nil, fmt.Errorf("the %s role's skill has no instructions", role)
	}
	return &Role{instructions: instructions, origin: origin, command: command, agent: agentID}, nil
}

// skillBody is a skill's text without its front matter, which describes the
// skill to a model choosing among skills: this one is always in force.
func skillBody(skill string) string {
	if rest, ok := strings.CutPrefix(skill, "---\n"); ok {
		// The front matter ends at the next line that is only ---, which may be
		// the first line or the last.
		rest = "\n" + rest
		if _, body, ok := strings.Cut(rest, "\n---\n"); ok {
			return strings.TrimSpace(body)
		}
		if strings.HasSuffix(rest, "\n---") {
			return ""
		}
	}
	return strings.TrimSpace(skill)
}

// Instruct puts the role's instructions before the Agent's own.
func (r *Role) Instruct(instruction string) string {
	if r == nil {
		return instruction
	}
	if strings.TrimSpace(instruction) == "" {
		return r.instructions
	}
	return r.instructions + "\n\n" + instruction
}

// Wrap returns an executor that runs each turn of inner with the role's memory
// held by lane-state. Without a role it returns inner.
func (r *Role) Wrap(inner a2asrv.AgentExecutor, logger *slog.Logger) a2asrv.AgentExecutor {
	if r == nil {
		return inner
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &executor{
		inner:  inner,
		logger: logger,
		turns:  make(chan struct{}, 1),
		// The report names the Agent and the kagent session it is given.
		open: func(ctx context.Context, session string) (hold, error) {
			return openSession(ctx, identified(r.agent, session), r.command, r.origin, "--session")
		},
	}
}

// placeholder is what kagent's ADK reads as session state in an instruction:
// the same expression as google.golang.org/adk's instruction processor.
var placeholder = regexp.MustCompile(`{+[^{}]*}+`)

// literal keeps the role's text as written. ADK replaces {name} with session
// state and fails the turn when there is no such state, but it leaves a
// placeholder that follows `$` or `\` as it is.
func literal(text string) string {
	var escaped strings.Builder
	last := 0
	for _, match := range placeholder.FindAllStringIndex(text, -1) {
		start := match[0]
		if start > 0 && strings.IndexByte(`$\`, text[start-1]) >= 0 {
			continue
		}
		escaped.WriteString(text[last:start])
		escaped.WriteByte('\\')
		last = start
	}
	escaped.WriteString(text[last:])
	return escaped.String()
}
