package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// maxLimitText is the most a report shows of what a provider said about its limits.
const maxLimitText = 2000

// usageWindow is one limit of a plan: how much of it is used, and when it starts again.
type usageWindow struct {
	Name    string
	Used    float64 // percent
	Resets  time.Time
	Minutes int64 // zero when the provider does not name the length
}

// usageLimits is what a run's stream said last about the plan's limits. Nothing
// here stops a run or fails it: a limit that cannot be read is left out.
type usageLimits struct {
	windows map[string]usageWindow
	// said is the provider's own last words. The report shows them when no
	// window could be read, and always for Claude Code, whose documentation
	// does not say what an event holds.
	said    string
	sayMore bool
}

func (l *usageLimits) add(name string, used *float64, resets, minutes int64) {
	if name == "" || used == nil || math.IsNaN(*used) || *used < 0 || resets <= 0 {
		return
	}
	if l.windows == nil {
		l.windows = map[string]usageWindow{}
	}
	at := time.Unix(resets, 0)
	if resets > 1e12 { // Codex's documentation names both seconds and milliseconds.
		at = time.UnixMilli(resets)
	}
	l.windows[name] = usageWindow{Name: name, Used: *used, Resets: at.UTC(), Minutes: minutes}
}

func (l *usageLimits) say(raw json.RawMessage) {
	var text bytes.Buffer
	if json.Compact(&text, raw) == nil {
		l.said = text.String()
	}
}

// readClaude reads the `rate_limit_info` of a rate_limit_event. Its shares go
// from 0 to 1.
func (l *usageLimits) readClaude(info json.RawMessage) {
	type window struct {
		Utilization *float64
		ResetsAt    int64
	}
	var event struct {
		window
		RateLimitType  string
		UnifiedWindows map[string]json.RawMessage
	}
	l.say(info)
	l.sayMore = true
	if json.Unmarshal(info, &event) != nil {
		return
	}
	add := func(name string, w window) {
		if w.Utilization != nil {
			percent := *w.Utilization * 100
			l.add(name, &percent, w.ResetsAt, 0)
		}
	}
	for name, raw := range event.UnifiedWindows {
		var w window
		if json.Unmarshal(raw, &w) == nil {
			add(name, w)
		}
	}
	add(event.RateLimitType, event.window)
}

// readCodex reads the params of an account/rateLimits/updated notification. A
// null in it takes nothing back that an earlier one said.
func (l *usageLimits) readCodex(params json.RawMessage) {
	type window struct {
		UsedPercent        *float64
		WindowDurationMins int64
		ResetsAt           int64
	}
	type limit struct {
		LimitID            string
		Primary, Secondary *window
	}
	var update struct {
		RateLimits limit
		// The answer to account/rateLimits/read also names every limit by its id.
		RateLimitsByLimitID map[string]limit
	}
	if json.Unmarshal(params, &update) != nil {
		l.say(params)
		return
	}
	if plan, ok := update.RateLimitsByLimitID["codex"]; ok && (plan.Primary != nil || plan.Secondary != nil) {
		plan.LimitID = "codex"
		update.RateLimits = plan
	}
	// Other limits, such as one model's own, say nothing about the plan.
	if id := update.RateLimits.LimitID; id != "" && id != "codex" {
		return
	}
	l.say(params)
	for name, w := range map[string]*window{"primary": update.RateLimits.Primary, "secondary": update.RateLimits.Secondary} {
		if w != nil {
			l.add(name, w.UsedPercent, w.ResetsAt, w.WindowDurationMins)
		}
	}
}

// facts are the report's lines: one for each window, and the
// provider's own words where those are wanted.
func (l *usageLimits) facts() []string {
	windows := make([]usageWindow, 0, len(l.windows))
	for _, w := range l.windows {
		windows = append(windows, w)
	}
	slices.SortFunc(windows, func(a, b usageWindow) int { return cmp.Compare(a.Name, b.Name) })
	var lines []string
	for _, w := range windows {
		length := ""
		if w.Minutes > 0 {
			length = fmt.Sprintf(" of %d minutes", w.Minutes)
		}
		lines = append(lines, fmt.Sprintf("Usage limit %s%s: %.1f%% used, resets %s", oneLine(w.Name, 64), length, w.Used, w.Resets.Format(time.RFC3339)))
	}
	if l.said != "" && (l.sayMore || len(lines) == 0) {
		lines = append(lines, "Usage limit, in the provider's words: "+oneLine(l.said, maxLimitText))
	}
	return lines
}

func oneLine(text string, most int) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > most {
		text = strings.ToValidUTF8(text[:most], "")
	}
	return text
}

// line is the transcript's line on the plan's week, or "" when it is not known. A
// program that picks the next model reads it (devantler-tech/kturbine).
func (l *usageLimits) line() string {
	w, ok := l.weekly()
	if !ok || w.Used > 100 {
		return ""
	}
	return fmt.Sprintf("[lane] the plan's week is %.1f%% used and ends %s", w.Used, w.Resets.Format(time.RFC3339))
}
