package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// effortsVariable gives single Agents of one harness a reasoning level of their
// own, as a JSON object from namespace/name to the level. kagent has no field for
// it, and a harness's variables are the same for all its Agents. An Agent that is
// not named keeps the harness's own level.
const effortsVariable = "LANE_MODEL_EFFORTS"

// unknownEffort is what a transcript says of a turn whose level cannot be read,
// so the line is never missing and never a guess.
const unknownEffort = "unknown"

var (
	settableEfforts = []string{"low", "medium", "high", "xhigh", "max"}
	effortName      = regexp.MustCompile(`^[a-z]{1,16}$`)
)

// agentEffort returns the level the table gives this run's Agent, or "" when it
// names none. The whole table is checked, so a typo in one line stops the
// harness instead of running at another level.
func agentEffort(attributes, configuration string) (string, error) {
	if configuration == "" {
		return "", nil
	}
	var levels map[string]string
	if err := json.Unmarshal([]byte(configuration), &levels); err != nil || len(levels) == 0 {
		return "", errors.New("invalid reasoning levels")
	}
	for agent, level := range levels {
		namespace, name, qualified := strings.Cut(agent, "/")
		if !qualified || namespace == "" || name == "" || strings.Contains(name, "/") {
			return "", errors.New("a reasoning level requires a qualified agent")
		}
		if !slices.Contains(settableEfforts, level) {
			return "", fmt.Errorf("%s is not a reasoning level: %q", agent, level)
		}
	}
	agentID, err := compiledAgentID(attributes)
	if err != nil {
		return "", err
	}
	return levels[agentID], nil
}

// codexEfforts collects the levels of one turn, in the order first seen.
type codexEfforts []string

func (e *codexEfforts) add(level string) {
	if !effortName.MatchString(level) {
		level = unknownEffort
	}
	if !slices.Contains(*e, level) {
		*e = append(*e, level)
	}
}

// readRoot adds what Codex wrote down for this turn of the root thread. The
// run's commands can write to that file, so it only ever adds a level to the one
// the app-server was asked for or named itself.
func (e *codexEfforts) readRoot(sessions, thread, turnID string) {
	found := false
	if path, _ := codexRollout(sessions, thread); path != "" {
		for _, turn := range rolloutTurns(path) {
			if turn.TurnID == turnID {
				e.add(turn.Effort)
				found = true
			}
		}
	}
	if !found {
		e.add(unknownEffort)
	}
}

// line is the transcript's line on the levels. The engine that compares levels
// reads it word for word (devantler-tech/kturbine).
func (e codexEfforts) line() string {
	return "[lane] this turn ran at " + strings.Join(e, ", ") + " effort"
}
