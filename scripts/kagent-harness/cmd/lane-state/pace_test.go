package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestThePaceIsALineToTheReset(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	const lead = 6 * time.Hour // so the line rises for 162 hours
	for name, tc := range map[string]struct {
		used  float64
		left  time.Duration
		name  string
		mins  int64
		ahead bool
		want  string
	}{
		"behind the line":            {used: 40, left: 87 * time.Hour, name: "seven_day", want: "40.0% of the week's limit used, 50.0% planned by now and 0.0 points of slack, so the run works"},
		"ahead of the line":          {used: 51, left: 87 * time.Hour, name: "seven_day", ahead: true, want: "51.0% of the week's limit used, 50.0% planned by now and 0.0 points of slack, so the run ends before any work"},
		"on the line":                {used: 50, left: 87 * time.Hour, name: "seven_day", want: "so the run works"},
		"a new week":                 {used: 0, left: week, name: "seven_day", want: "0.0% planned by now and 0.0 points of slack, so the run works"},
		"the last hours take it all": {used: 99, left: 3 * time.Hour, name: "seven_day", want: "100.0% planned by now and 0.0 points of slack, so the run works"},
		"nothing left":               {used: 100, left: 3 * time.Hour, name: "seven_day", ahead: true, want: "ends before any work"},
		"Codex names the length":     {used: 51, left: 87 * time.Hour, name: "primary", mins: 10080, ahead: true, want: "ends before any work"},
		"only a shorter limit":       {used: 99, left: time.Hour, name: "five_hour", mins: 300, want: "could not be read, so the run works"},
		"a reset in the past":        {used: 100, left: -time.Hour, name: "seven_day", want: "could not be read, so the run works"},
		"more than there is":         {used: 125, left: 87 * time.Hour, name: "seven_day", want: "could not be read, so the run works"},
		"a reset too far away":       {used: 100, left: week + time.Hour, name: "seven_day", want: "could not be read, so the run works"},
	} {
		t.Run(name, func(t *testing.T) {
			var limits usageLimits
			limits.add(tc.name, &tc.used, now.Add(tc.left).Unix(), tc.mins)
			ahead, _, fact := paceOf(&limits, now, pace{lead: lead})
			if ahead != tc.ahead || !strings.Contains(fact, tc.want) {
				t.Fatalf("ahead=%v %q, want ahead=%v %q", ahead, fact, tc.ahead, tc.want)
			}
		})
	}
	if ahead, _, _ := paceOf(&usageLimits{}, now, pace{lead: lead}); ahead {
		t.Fatal("an unknown limit held a run back")
	}
}

// Codex reviews pull requests on the same plan, so the Engineer leaves it a share.
func TestAReserveKeepsAShareForOtherWork(t *testing.T) {
	now := time.Now()
	const lead = 6 * time.Hour
	for name, tc := range map[string]struct {
		used  float64
		left  time.Duration
		ahead bool
	}{
		"halfway, behind the lower line": {used: 44, left: 87 * time.Hour},
		"halfway, ahead of it":           {used: 46, left: 87 * time.Hour, ahead: true},
		"right before the last hours":    {used: 91, left: 6*time.Hour + time.Minute, ahead: true},
		"right before them, below it":    {used: 89, left: 6*time.Hour + time.Minute},
		"the last hours begin":           {used: 91, left: 6*time.Hour - time.Minute},
		"the last hours, nothing left":   {used: 100, left: 3 * time.Hour, ahead: true},
		"a new week":                     {used: 0, left: week},
	} {
		var limits usageLimits
		limits.add("primary", &tc.used, now.Add(tc.left).Unix(), 10080)
		if ahead, _, fact := paceOf(&limits, now, pace{lead: lead, reserve: 10}); ahead != tc.ahead {
			t.Errorf("%s: ahead=%v %q", name, ahead, fact)
		}
	}
}

func TestTheReserveIsASettingOfTheLane(t *testing.T) {
	for reserve, want := range map[string]string{
		"":     "50% used, so it works",
		"10":   "50% used, so it ends",
		"100":  "not valid",
		"-1":   "not valid",
		"NaN":  "not valid",
		"much": "not valid",
	} {
		t.Setenv(paceLeadVariable, "6h")
		t.Setenv(paceReserveVariable, reserve)
		t.Setenv(paceLimitsVariable, claudeLimits(0.5))
		healthChecks(t, "exit 0", "exit 0")
		var record runRecord
		ahead := checkPace(t.Context(), false, nil, &record)
		got := "50% used, so it works"
		if strings.Contains(record.Facts[0], "not valid") {
			got = "not valid"
		}
		if ahead {
			got = "50% used, so it ends"
		}
		if got != want {
			t.Errorf("reserve %q: %s, want %s: %q", reserve, got, want, record.Facts)
		}
	}
}

// The answer to account/rateLimits/read names the plan's limit twice. The one
// under its own id counts.
func TestThePlansOwnLimitCounts(t *testing.T) {
	now := time.Now()
	resets := now.Add(87 * time.Hour).Unix()
	limit := func(id string, used int) string {
		return fmt.Sprintf(`{"limitId":%q,"primary":{"usedPercent":%d,"windowDurationMins":10080,"resetsAt":%d}}`, id, used, resets)
	}
	for name, tc := range map[string]struct {
		answer string
		want   string
	}{
		"both agree":           {`{"rateLimits":` + limit("codex", 90) + `,"rateLimitsByLimitId":{"codex":` + limit("codex", 90) + `}}`, "90.0% of"},
		"they disagree":        {`{"rateLimits":` + limit("codex", 90) + `,"rateLimitsByLimitId":{"codex":` + limit("codex", 10) + `}}`, "10.0% of"},
		"another limit first":  {`{"rateLimits":` + limit("premium", 90) + `,"rateLimitsByLimitId":{"codex":` + limit("codex", 10) + `,"premium":` + limit("premium", 90) + `}}`, "10.0% of"},
		"only under its id":    {`{"rateLimitsByLimitId":{"codex":` + limit("", 10) + `}}`, "10.0% of"},
		"its own one is empty": {`{"rateLimits":` + limit("codex", 90) + `,"rateLimitsByLimitId":{"codex":{"primary":null}}}`, "90.0% of"},
		"another limit alone":  {`{"rateLimits":` + limit("premium", 90) + `}`, "could not be read"},
	} {
		var limits usageLimits
		limits.readCodex(json.RawMessage(tc.answer))
		if _, _, fact := paceOf(&limits, now, pace{lead: 6 * time.Hour}); !strings.Contains(fact, tc.want) {
			t.Errorf("%s: %q, want %q", name, fact, tc.want)
		}
	}
}

// The provider reset the week early: the same use is far behind the new line's
// end and ahead of its start, and only what the provider names now counts.
func TestAnEarlyResetMovesTheLine(t *testing.T) {
	now := time.Now()
	var limits usageLimits
	used := 80.0
	limits.add("seven_day", &used, now.Add(80*time.Hour).Unix(), 0)
	if ahead, _, _ := paceOf(&limits, now, pace{}); !ahead {
		t.Fatal("80% after half the week is ahead")
	}
	used = 1
	limits.add("seven_day", &used, now.Add(160*time.Hour).Unix(), 0)
	if ahead, _, _ := paceOf(&limits, now, pace{}); ahead {
		t.Fatal("the new week still used the old one's share")
	}
}

func claudeLimits(used float64) string {
	return fmt.Sprintf(`{"rateLimitType":"seven_day","utilization":%v,"resetsAt":%d}`+"\n", used, time.Now().Add(84*time.Hour).Unix())
}

func TestAClaudeRunAheadOfItsPaceEndsBeforeAnyWork(t *testing.T) {
	recording(t)
	claudeHome(t)
	t.Setenv(paceLeadVariable, "6h")
	t.Setenv(paceLimitsVariable, claudeLimits(0.9))
	healthChecks(t, "exit 0", "exit 0")
	store := newTestStore(t)
	store.log = &eventLog{}
	started := filepath.Join(t.TempDir(), "started")
	var output strings.Builder
	if err := run(t.Context(), store.url, []string{"sh", "-ec", `touch "` + started + `"; ` + claudeTurn("success")}, nil, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(started); err == nil {
		t.Fatal("Claude Code was started")
	}
	if store.writes != 0 || store.releases != 0 {
		t.Fatalf("writes=%d releases=%d: the run took the memory", store.writes, store.releases)
	}
	var kinds []string
	for line := range strings.Lines(output.String()) {
		var frame struct {
			Type, Subtype, Result string
			Session               string `json:"session_id"`
		}
		if json.Unmarshal([]byte(line), &frame) != nil || !uuidShape.MatchString(frame.Session) {
			t.Fatalf("not a frame of a session: %s", line)
		}
		kinds = append(kinds, frame.Type+" "+frame.Subtype)
	}
	if got := strings.Join(kinds, ","); got != "system init,assistant ,result success" {
		t.Fatalf("got the frames %s", got)
	}
	_, report := store.recordFile(t, runsFolder+today()+"/report-")
	for _, want := range []string{"- Harness: claude-code\n", "- Outcome: completed\n", "- Transcript: none\n", "- Pace: 90.0% of the week's limit used, ", "so the run ends before any work\n", "- Usage limit seven_day: 90.0% used"} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s", want, report)
		}
	}
}

// healthChecks is a checkout whose two checks do as told.
func healthChecks(t *testing.T, platform, heads string) {
	t.Helper()
	checkout := t.TempDir()
	scripts := filepath.Join(checkout, ".claude", "scripts")
	if err := os.MkdirAll(scripts, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"platform-live-health.sh":  platform,
		"main-head-rung0-probe.sh": `[ "$*" = "--org devantler-tech" ] || exit 64; ` + heads,
	} {
		if err := os.WriteFile(filepath.Join(scripts, name), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LANE_CODEX_CHECKOUT", checkout)
}

func TestARunAheadOfItsPaceWorksUnlessNothingIsBroken(t *testing.T) {
	previous := healthTime
	healthTime = 2 * time.Second
	t.Cleanup(func() { healthTime = previous })
	for name, tc := range map[string]struct{ platform, heads, want string }{
		"nothing broken":     {"exit 0", "exit 0", ""},
		"platform broken":    {"exit 1", "exit 0", "something is broken on the platform, so"},
		"head broken":        {"exit 0", "exit 1", "something is broken on the main branches, so"},
		"platform not known": {"exit 2", "exit 0", "the check of the platform could not tell, so"},
		"both":               {"exit 1", "exit 2", "something is broken on the platform and the check of the main branches could not tell, so"},
		"never answers":      {"exit 0", "sleep 30; exit 0", "the check of the main branches could not tell, so"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(paceLeadVariable, "6h")
			t.Setenv(paceLimitsVariable, claudeLimits(0.9))
			healthChecks(t, tc.platform, tc.heads)
			record, begun := &runRecord{}, time.Now()
			ahead := checkPace(t.Context(), false, nil, record)
			facts := strings.Join(record.Facts, "\n")
			if ahead != (tc.want == "") || !strings.Contains(facts, tc.want) || (tc.want == "" && len(record.Facts) != 1) {
				t.Fatalf("ahead %t: %q", ahead, facts)
			}
			if time.Since(begun) > 6*time.Second {
				t.Fatal("a check held up the run")
			}
		})
	}
	t.Run("no checks", func(t *testing.T) {
		if trouble := findTrouble(t.Context(), t.TempDir()); !strings.Contains(trouble, "could not tell") {
			t.Fatalf("missing checks count as proof: %q", trouble)
		}
	})
}

func TestAClaudeRunWorksUnlessItIsAhead(t *testing.T) {
	for name, tc := range map[string]struct{ lead, limits, want string }{
		"behind":              {"6h", claudeLimits(0.1), "- Pace: 10.0% of the week's limit used, "},
		"no limits":           {"6h", "", "- Pace: the week's limit could not be read, so the run works\n"},
		"limits not JSON":     {"6h", "none\n", "- Pace: the week's limit could not be read, so the run works\n"},
		"not a paced lane":    {"", claudeLimits(0.9), ""},
		"a setting not valid": {"soon", claudeLimits(0.9), "- Pace: the lane's setting is not valid, so the run works\n"},
	} {
		t.Run(name, func(t *testing.T) {
			recording(t)
			claudeHome(t)
			t.Setenv(paceLeadVariable, tc.lead)
			t.Setenv(paceLimitsVariable, tc.limits)
			store := newTestStore(t)
			var output strings.Builder
			if err := run(t.Context(), store.url, []string{"sh", "-ec", claudeTurn("success")}, nil, &output, io.Discard); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), "one PR merged") {
				t.Fatalf("the run did not work: %s", output.String())
			}
			_, report := store.recordFile(t, runsFolder+today()+"/report-")
			if !strings.Contains(report, tc.want) || (tc.want == "" && strings.Contains(report, "Pace:")) {
				t.Fatalf("the report lacks %q:\n%s", tc.want, report)
			}
		})
	}
}

const codexDriver = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}
{"jsonrpc":"2.0","method":"initialized","params":{}}
{"jsonrpc":"2.0","id":2,"method":"thread/start","params":{"cwd":"/data/workspace"}}
{"jsonrpc":"2.0","id":3,"method":"turn/start","params":{"threadId":"x","input":[]}}
`

// codexLimits is an app-server that answers the question about its limits.
func codexLimits(used int, asked string) string {
	return fmt.Sprintf(`while IFS= read -r request; do
		case "$request" in
		*account/rateLimits/read*) printf x >>%q
			printf '%%s\n' '{"id":1,"result":{}}' '{"id":2,"result":{"rateLimits":{"limitId":"codex","primary":{"usedPercent":%d,"windowDurationMins":10080,"resetsAt":%d}}}}' ;;
		*turn/start*) echo "a turn was started" >&2; exit 1 ;;
		esac
	done`, asked, used, time.Now().Add(84*time.Hour).Unix())
}

func TestACodexRunAheadOfItsPaceEndsBeforeAnyWork(t *testing.T) {
	recording(t)
	f := newSignInFixture(t, storedSignIn)
	t.Setenv(paceLeadVariable, "6h")
	healthChecks(t, "exit 0", "exit 0")
	asked := filepath.Join(t.TempDir(), "asked")
	var output, stderr bytes.Buffer
	// The question's app-server refreshes the sign-in, which must be saved.
	script := `printf '%s' '` + refreshedSignIn + `' >"$CODEX_HOME/auth.json"; ` + codexLimits(90, asked)
	args := []string{"--codex-stdio", "--sign-in", f.signIn.url, "sh", "-ec", script}
	if err := run(t.Context(), f.memory.url, args, strings.NewReader(codexDriver), &output, &stderr); err != nil {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	if got, _ := os.ReadFile(asked); string(got) != "x" {
		t.Fatalf("the limits were asked for %d times", len(got))
	}
	var answers []string
	for line := range strings.Lines(output.String()) {
		var frame struct {
			ID     json.Number
			Method string
		}
		if json.Unmarshal([]byte(line), &frame) != nil {
			t.Fatalf("not a frame: %s", line)
		}
		answers = append(answers, frame.ID.String()+frame.Method)
	}
	if got := strings.Join(answers, ","); got != "1,2,3,item/agentMessage/delta,turn/completed" {
		t.Fatalf("got the frames %s", got)
	}
	if f.memory.writes != 0 || f.memory.releases != 0 {
		t.Fatal("the run took the memory")
	}
	f.assertSignIn(t, refreshedSignIn, 1, 1)
	f.assertCleaned(t)
	_, report := f.memory.recordFile(t, runsFolder+today()+"/report-")
	if !strings.Contains(report, "- Pace: 90.0% of the week's limit used, ") {
		t.Fatalf("the report does not say why it ended:\n%s", report)
	}
}

// Codex that cannot answer, answers with an error or never answers starts the turn.
func TestCodexWithoutAnAnswerStaysUnknown(t *testing.T) {
	previous := limitsTime
	limitsTime = 300 * time.Millisecond
	t.Cleanup(func() { limitsTime = previous })
	for name, script := range map[string]string{
		"ends":    `exit 1`,
		"refuses": `printf '%s\n' '{"id":1,"result":{}}' '{"id":2,"error":{"code":-32600,"message":"chatgpt authentication required"}}'; cat >/dev/null`,
		"silent":  `exec sleep 20`,
		"no JSON": `echo hello; cat >/dev/null`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(paceLeadVariable, "6h")
			record, begun := &runRecord{}, time.Now()
			if checkPace(context.Background(), true, []string{"sh", "-c", script}, record) {
				t.Fatal("an unknown limit held the run back")
			}
			if len(record.Facts) != 1 || !strings.Contains(record.Facts[0], "could not be read") {
				t.Fatalf("got %q", record.Facts)
			}
			if time.Since(begun) > 5*time.Second {
				t.Fatal("the question held up the run")
			}
		})
	}
}

// A Codex run far enough behind its line is quicker for more of the plan. A run
// that is close to the line, ahead of it or in the dark is not.
func TestOnlyARunFarBehindItsPaceIsFast(t *testing.T) {
	answer := func(used float64, left time.Duration) string {
		return fmt.Sprintf(`{"rateLimits":{"limitId":"codex","primary":{"usedPercent":%v,"windowDurationMins":10080,"resetsAt":%d}}}`,
			used, time.Now().Add(left).Unix())
	}
	const halfway = 87 * time.Hour // with a lead of 6 hours and a reserve of 10, the line is at 45
	const ordinary, fast = "Speed: the ordinary tier", "Speed: the fast tier, "
	for name, tc := range map[string]struct {
		answer, setting, platform string
		fast, ends                bool
		says                      string
	}{
		"far behind":                    {answer(20, halfway), "10", "exit 0", true, false, fast},
		"a little behind":               {answer(40, halfway), "10", "exit 0", false, false, ordinary},
		"on pace":                       {answer(44.9, halfway), "10", "exit 0", false, false, ordinary},
		"ahead":                         {answer(60, halfway), "10", "exit 0", false, true, "so the run ends before any work"},
		"ahead, but something broke":    {answer(60, halfway), "10", "exit 1", false, false, "so the run works after all"},
		"near the reset, much left":     {answer(50, 3*time.Hour), "10", "exit 0", true, false, fast},
		"near the reset, nearly used":   {answer(95, 3*time.Hour), "10", "exit 0", false, false, ordinary},
		"right before it, only reserve": {answer(91, 7*time.Hour), "10", "exit 0", false, true, "so the run ends before any work"},
		"the reset now comes early":     {answer(40, 20*time.Hour), "10", "exit 0", true, false, fast},
		"a week that began early":       {answer(0, week-time.Minute), "10", "exit 0", false, false, ordinary},
		"unreadable":                    {`{}`, "10", "exit 0", false, false, "could not be read, so the run works"},
		"a lane without a fast tier":    {answer(20, halfway), "", "exit 0", false, false, "so the run works"},
		"a setting that is not valid":   {answer(20, halfway), "soon", "exit 0", false, false, "the lane's setting is not valid"},
		"a setting that is always fast": {answer(44.9, halfway), "0", "exit 0", false, false, "the lane's setting is not valid"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(paceLeadVariable, "6h")
			t.Setenv(paceReserveVariable, "10")
			t.Setenv(paceFastVariable, tc.setting)
			healthChecks(t, tc.platform, "exit 0")
			server := `while IFS= read -r request; do case "$request" in *rateLimits/read*) printf '%s\n' '{"id":2,"result":` + tc.answer + `}' ;; esac; done`
			record := &runRecord{}
			ends := checkPace(t.Context(), true, []string{"sh", "-ec", server}, record)
			facts := strings.Join(record.Facts, "\n")
			if record.fast != tc.fast || ends != tc.ends || !strings.Contains(facts, tc.says) {
				t.Fatalf("fast=%t ends=%t %q, want fast=%t ends=%t %q", record.fast, ends, facts, tc.fast, tc.ends, tc.says)
			}
		})
	}
}

// Claude Code's quicker mode is billed on top of the plan, so no Claude run gets one.
func TestAClaudeRunHasNoFastTier(t *testing.T) {
	t.Setenv(paceLeadVariable, "6h")
	t.Setenv(paceFastVariable, "10")
	t.Setenv(paceLimitsVariable, claudeLimits(0.1))
	record := &runRecord{}
	if checkPace(t.Context(), false, nil, record) || record.fast || strings.Contains(strings.Join(record.Facts, "\n"), "Speed:") {
		t.Fatalf("fast=%t %q", record.fast, record.Facts)
	}
}

// Codex takes the tier as a setting before its command.
func TestAFastRunAsksCodexForTheTier(t *testing.T) {
	recording(t)
	for want, fast := range map[string]bool{"app-server --stdio\n": false, "-c service_tier=\"priority\" app-server --stdio\n": true} {
		folder := t.TempDir()
		program, got := filepath.Join(folder, "codex"), filepath.Join(folder, "args")
		if err := os.WriteFile(program, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >'"+got+"'\n"), 0700); err != nil {
			t.Fatal(err)
		}
		args := []string{program, "app-server", "--stdio"}
		_, _, _ = runCodex(t.Context(), args, nil, io.Discard, io.Discard, "", &runRecord{fast: fast})
		if text, err := os.ReadFile(got); err != nil || string(text) != want {
			t.Errorf("fast=%t: Codex got %q, want %q (%v)", fast, text, want, err)
		}
		if len(args) != 3 {
			t.Error("the caller's arguments changed")
		}
	}
}

// A plan is shared with other work, so a run may be ahead of its line for a while,
// by less and less until the line's end.
func TestTheSlackShrinksToTheEndOfTheLine(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		used, slack float64
		left        time.Duration
		ahead       bool
		says        string
	}{
		"the week's start":              {used: 14, slack: 15, left: week, says: "15.0 points of slack"},
		"the week's start, too much":    {used: 16, slack: 15, left: week, ahead: true},
		"halfway, within half of it":    {used: 57, slack: 15, left: 87 * time.Hour, says: "7.5 points of slack"},
		"halfway, beyond it":            {used: 58, slack: 15, left: 87 * time.Hour, ahead: true},
		"halfway without any":           {used: 51, left: 87 * time.Hour, ahead: true, says: "0.0 points of slack"},
		"the line's end":                {used: 99.9, slack: 15, left: 6 * time.Hour, says: "0.0 points of slack"},
		"after it, but nothing is left": {used: 100, slack: 15, left: time.Hour, ahead: true},
	} {
		var limits usageLimits
		limits.add("seven_day", &tc.used, now.Add(tc.left).Unix(), 0)
		if ahead, _, fact := paceOf(&limits, now, pace{lead: 6 * time.Hour, slack: tc.slack}); ahead != tc.ahead || !strings.Contains(fact, tc.says) {
			t.Errorf("%s: ahead=%t %q", name, ahead, fact)
		}
	}
	var limits usageLimits
	used := 92.0
	limits.add("primary", &used, now.Add(7*time.Hour).Unix(), 10080)
	if ahead, _, _ := paceOf(&limits, now, pace{lead: 6 * time.Hour, reserve: 10, slack: 15}); !ahead {
		t.Error("the slack used the reserve before the last hours")
	}
}

func TestTheSlackIsASettingOfTheLane(t *testing.T) {
	healthChecks(t, "exit 0", "exit 0")
	t.Setenv(paceLeadVariable, "6h")
	t.Setenv(paceLimitsVariable, claudeLimits(0.55)) // the line is at 51.9
	for setting, ends := range map[string]bool{"": true, "2": true, "15": false, "-1": false, "much": false} {
		t.Setenv(paceSlackVariable, setting)
		record := &runRecord{}
		if got := checkPace(t.Context(), false, nil, record); got != ends {
			t.Errorf("slack %q: ends=%t %q", setting, got, record.Facts)
		}
	}
}

func TestUrgentWorkThatCanStartLetsARunWork(t *testing.T) {
	for name, tc := range map[string]struct {
		list string
		want string
	}{
		"urgent":         {`echo "board-flow-fields: ready=2 startable=1 x"; echo "business Urgent site#1 effort=-"`, "urgent work can start, so the run works after all"},
		"only high":      {`echo "business High site#1 effort=-"`, ""},
		"not refined":    {`echo "refine Urgent site#1 effort=-"`, ""},
		"cannot be read": {`echo "business Urgent site#1 effort=-"; exit 2`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			healthChecks(t, "exit 0", "exit 0")
			script := filepath.Join(os.Getenv("LANE_CODEX_CHECKOUT"), ".claude", "scripts", "board-flow-fields.sh")
			if err := os.WriteFile(script, []byte("#!/bin/sh\n[ \"$*\" = \"--ready --limit 0\" ] || exit 64\n"+tc.list+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv(paceLeadVariable, "6h")
			t.Setenv(paceLimitsVariable, claudeLimits(0.9))
			record := &runRecord{}
			ends := checkPace(t.Context(), false, nil, record)
			if facts := strings.Join(record.Facts, "\n"); ends != (tc.want == "") || !strings.Contains(facts, tc.want) {
				t.Fatalf("ends=%t %q", ends, facts)
			}
		})
	}
}

// A week that is to be used up days before its reset still leaves the reserve free until
// the last hours.
func TestALongLeadKeepsTheReserve(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		left  time.Duration
		used  float64
		ahead bool
	}{
		{71 * time.Hour, 94, false},
		{71 * time.Hour, 96, true},
		{7 * time.Hour, 96, true},
		{5 * time.Hour, 96, false},
		{5 * time.Hour, 100, true},
	} {
		limits := usageLimits{windows: map[string]usageWindow{"seven_day": {Name: "seven_day", Used: tc.used, Resets: now.Add(tc.left)}}}
		if ahead, _, fact := paceOf(&limits, now, pace{lead: 72 * time.Hour, reserve: 5, slack: 15}); ahead != tc.ahead {
			t.Errorf("%s before the reset with %.0f%% used: ahead=%t, want %t: %s", tc.left, tc.used, ahead, tc.ahead, fact)
		}
	}
}
