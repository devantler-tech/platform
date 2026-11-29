package main

import (
	"bytes"
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// TestReplyThreadingIsDeclaredForSignedInSendersOnly pins the one script, matched by
// its name so that a rerun updates it, and the expression that runs it. Both schemas
// name the fields alike: v1.0.3's SieveSystemScript (crates/registry/src/schema/
// structs.rs) has name, description, isActive and contents, and MtaStageData.script.
func TestReplyThreadingIsDeclaredForSignedInSendersOnly(t *testing.T) {
	for _, version := range []string{"", "1.0.2", "1.0.3"} {
		v := productionFixture()
		v.RuntimeVersion = version
		plan, err := render(v)
		if err != nil {
			t.Fatal(err)
		}
		scripts, stages := 0, 0
		for _, line := range bytes.Split(bytes.TrimSpace(plan), []byte("\n")) {
			var op struct {
				Type    string `json:"@type"`
				Object  string
				MatchOn []string
				Value   map[string]any
			}
			if err := json.Unmarshal(line, &op); err != nil {
				t.Fatal(err)
			}
			switch op.Object {
			case "SieveSystemScript":
				scripts++
				want := map[string]any{"reply-threading": map[string]any{"name": "reply-threading", "isActive": true, "contents": replyThreadingText}}
				if op.Type != "upsert" || !reflect.DeepEqual(op.MatchOn, []string{"name"}) || !reflect.DeepEqual(op.Value, want) {
					t.Fatalf("runtime %q: the script is not one object matched by its name: %v", version, op)
				}
				if stages != 0 {
					t.Fatalf("runtime %q: the script is named before it is declared", version)
				}
			case "MtaStageData":
				stages++
				want := map[string]any{"match": map[string]any{"0": map[string]any{"if": "authenticated_as != ''", "then": "'reply-threading'"}}, "else": "false"}
				if op.Type != "update" || !reflect.DeepEqual(op.Value["script"], want) {
					t.Fatalf("runtime %q: the script does not run for signed-in senders only: %v", version, op.Value["script"])
				}
			}
		}
		if scripts != 1 || stages != 1 {
			t.Fatalf("runtime %q declares %d scripts and %d DATA stages, want one of each", version, scripts, stages)
		}
	}
}

// TestReplyThreadingTextSurvivesStorage keeps the text in the form the server gives
// back: it trims white space at either end, and the readback takes a leading # for a
// reference to another declared object.
func TestReplyThreadingTextSurvivesStorage(t *testing.T) {
	if replyThreadingText != strings.TrimSpace(replyThreadingText) || strings.HasPrefix(replyThreadingText, "#") || replyThreadingText == "" {
		t.Fatal("the stored script would never read back as declared")
	}
}

// TestReplyThreadingOnlyAddsOneHeader keeps the script to commands that cannot rewrite,
// refuse, redirect or drop a message, and that cannot loop: the server has no time
// limit for a script, only a limit of instructions. Its one change is the last step.
func TestReplyThreadingOnlyAddsOneHeader(t *testing.T) {
	if !strings.HasPrefix(replyThreadingText, `require ["variables", "regex", "vnd.stalwart.expressions"];`+"\n") {
		t.Fatal("the script asks for more than it needs")
	}
	if !strings.HasSuffix(replyThreadingText, "\n  eval \"add_header('References', id)\";\n}") || strings.Count(replyThreadingText, "eval ") != 1 {
		t.Fatal("the script's one change is not its last step")
	}
	words := map[string]bool{}
	for _, word := range regexp.MustCompile(`:?[a-z_]+`).FindAllString(regexp.MustCompile(`"[^"]*"`).ReplaceAllString(replyThreadingText, ""), -1) {
		words[word] = true
	}
	want := map[string]bool{"require": true, "if": true, "allof": true, "not": true, "exists": true, "string": true, ":regex": true, "set": true, ":replace": true, "eval": true}
	if !reflect.DeepEqual(words, want) {
		t.Fatalf("the script uses %v", words)
	}
}

// TestReplyThreadingWritesOnlyPlainIdentifiers checks the script's own pattern: what it
// refuses is written nowhere, so a folded, commented, repeated or malformed Message-ID
// adds no reference, no second header and no overlong line.
func TestReplyThreadingWritesOnlyPlainIdentifiers(t *testing.T) {
	match := regexp.MustCompile(`string :regex "\$\{header\.message-id\[\*\]\.raw\}" "([^"]+)"`).FindStringSubmatch(replyThreadingText)
	if match == nil {
		t.Fatal("the script does not check every Message-ID header")
	}
	pattern := regexp.MustCompile(match[1])
	for value, plain := range map[string]bool{
		"<a@example.test>":                      true,
		" <a@example.test>":                     true,
		"<A-1.b+c=d_e/f$g%h@mail.example.test>": true,
		" <" + strings.Repeat("a", 900) + ">":   true,
		" <" + strings.Repeat("a", 901) + ">":   false,
		"":                                      false,
		"<>":                                    false,
		"a@example.test":                        false,
		"<a@example.test> (comment)":            false,
		"<a@example.test> <b@example.test>":     false,
		"<a@example.test>\r\n <b@example.test>": false,
		"<a@example.test>\n":                    false,
		"<a X-Injected: yes@example.test>":      false,
		"<a\tb@example.test>":                   false,
		"<a\x00b@example.test>":                 false,
		"<blåbær@example.test>":                 false,
		"<a<b@example.test>":                    false,
		"<a@example.test":                       false,
		"  <a@example.test>":                    false,
		"<a@example.test>\r\nX-Injected: <yes@example.test>": false,
	} {
		if pattern.MatchString(value) != plain {
			t.Fatalf("identifier %.40q accepted: %t, want %t", value, !plain, plain)
		}
	}
}

// TestCheckReportsReplyThreadingDrift reads the script and its expression back: the
// declared state matches, and a script or expression changed by hand is reported.
func TestCheckReportsReplyThreadingDrift(t *testing.T) {
	script := func(field string, value any) func(storedObjects) {
		return func(s storedObjects) { s["SieveSystemScript"]["reply-threading"][field] = value }
	}
	stage := func(value map[string]any) func(storedObjects) {
		return func(s storedObjects) { s["MtaStageData"]["singleton"]["script"] = value }
	}
	named := func(condition, then, otherwise string) map[string]any {
		return map[string]any{"match": map[string]any{"0": map[string]any{"if": condition, "then": then}}, "else": otherwise}
	}
	for name, tc := range map[string]struct {
		change func(storedObjects)
		object string
	}{
		"as declared": {},
		"another script beside": {change: func(s storedObjects) {
			s["SieveSystemScript"]["other"] = map[string]any{"id": "other", "name": "other", "isActive": true, "contents": "keep;"}
		}},
		"text changed":           {change: script("contents", replyThreadingText+"\ndiscard;"), object: "SieveSystemScript"},
		"text emptied":           {change: script("contents", "keep;"), object: "SieveSystemScript"},
		"switched off":           {change: script("isActive", false), object: "SieveSystemScript"},
		"renamed":                {change: script("name", "renamed"), object: "SieveSystemScript"},
		"removed":                {change: func(s storedObjects) { delete(s["SieveSystemScript"], "reply-threading") }, object: "SieveSystemScript"},
		"expression off":         {change: stage(map[string]any{"match": map[string]any{}, "else": "false"}), object: "MtaStageData"},
		"run for every message":  {change: stage(map[string]any{"match": map[string]any{}, "else": "'reply-threading'"}), object: "MtaStageData"},
		"run on one listener":    {change: stage(named("listener == 'submission'", "'reply-threading'", "false")), object: "MtaStageData"},
		"another script run":     {change: stage(named("authenticated_as != ''", "'other'", "false")), object: "MtaStageData"},
		"run for inbound too":    {change: stage(named("authenticated_as != ''", "'reply-threading'", "'reply-threading'")), object: "MtaStageData"},
		"a second branch stored": {change: stage(map[string]any{"match": map[string]any{"0": map[string]any{"if": "authenticated_as != ''", "then": "'reply-threading'"}, "1": map[string]any{"if": "true", "then": "'other'"}}, "else": "false"}), object: "MtaStageData"},
	} {
		t.Run(name, func(t *testing.T) {
			status, log := runCheck(checkInputs(t), newCheckServer(t, tc.change).URL)
			if tc.object == "" {
				if status != checkMatches {
					t.Fatalf("the declared state is reported as drift: %s", log)
				}
				return
			}
			if status != checkDrift || !strings.HasPrefix(log, "Email configuration drift in "+tc.object+":") {
				t.Fatalf("status %d: %s", status, log)
			}
		})
	}
}
