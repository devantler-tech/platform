package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const goodCopy = `{"spec":{"volume":"data-1x","pod":{"name":"private-mail-0","namespace":"private-mail"}},
	"status":{"phase":"Completed","snapshotID":"abc","progress":{"totalBytes":7,"bytesDone":7}}}`

const goodSchedule = `{"spec":{"template":{"defaultVolumesToFsBackup":true,"storageLocation":"default","ttl":"336h0m0s",
	"includedNamespaces":["*"],"excludedNamespaces":["velero"],"resourcePolicy":{"kind":"configmap","name":"velero-daily-volume-policies"}}}}`

// velero answers for one backup, which passes through the given states.
type velero struct {
	t        *testing.T
	schedule string
	states   []string
	copies   string
	created  map[string]any
	clock    time.Time
}

func (v *velero) call(_ context.Context, args ...string) ([]byte, error) {
	if !slices.Contains(args, "velero") {
		v.t.Fatalf("not in the namespace of Velero: %v", args)
	}
	switch args[0] + " " + args[1] {
	case "get schedules.velero.io":
		return []byte(v.schedule), nil
	case "create -n":
		raw, err := os.ReadFile(args[len(args)-1])
		if err != nil {
			return nil, err
		}
		return nil, json.Unmarshal(raw, &v.created)
	case "get backups.velero.io":
		state := v.states[0]
		if len(v.states) > 1 {
			v.states = v.states[1:]
		}
		if state == "" {
			return nil, errors.New("no answer")
		}
		return []byte(`{"status":` + state + `}`), nil
	case "get podvolumebackups.velero.io":
		return []byte(`{"items":[` + v.copies + `]}`), nil
	}
	v.t.Fatalf("unexpected call %v", args)
	return nil, nil
}

func (v *velero) run() (string, error) {
	var out bytes.Buffer
	o := operation{call: v.call, out: &out, now: func() time.Time { return v.clock }, sleep: func(d time.Duration) { v.clock = v.clock.Add(d) }}
	known, err := o.run(context.Background(), "copy-mail-files")
	if !known {
		v.t.Fatal("the operation is not known")
	}
	return out.String(), err
}

func TestCopyMail(t *testing.T) {
	done := `{"phase":"Completed"}`
	for name, test := range map[string]struct {
		schedule, copies, stops string
		states                  []string
	}{
		"complete":                     {states: []string{`{}`, "", `{"phase":"InProgress"}`, done}},
		"with errors":                  {states: []string{`{"phase":"Completed","errors":1}`}, stops: "with 1 errors"},
		"partly failed":                {states: []string{`{"phase":"PartiallyFailed"}`}, stops: "PartiallyFailed"},
		"refused":                      {states: []string{`{"phase":"FailedValidation"}`}, stops: "FailedValidation"},
		"never ends":                   {states: []string{`{"phase":"InProgress"}`}, stops: "did not end"},
		"never answers":                {states: []string{""}, stops: "no answer"},
		"without the mail volume":      {states: []string{done}, copies: strings.Replace(goodCopy, "data-1x", "other", 1), stops: "holds 0"},
		"of another pod":               {states: []string{done}, copies: strings.Replace(goodCopy, "private-mail-0", "other", 1), stops: "holds 0"},
		"of another namespace":         {states: []string{done}, copies: strings.Replace(goodCopy, `"private-mail"`, `"other"`, 1), stops: "holds 0"},
		"files not complete":           {states: []string{done}, copies: strings.Replace(goodCopy, `"bytesDone":7`, `"bytesDone":6`, 1), stops: "holds 0"},
		"files failed":                 {states: []string{done}, copies: strings.Replace(goodCopy, "Completed", "Failed", 1), stops: "holds 0"},
		"no files":                     {states: []string{done}, copies: strings.Replace(goodCopy, `"totalBytes":7,"bytesDone":7`, "", 1), stops: "holds 0"},
		"no stored copy":               {states: []string{done}, copies: strings.Replace(goodCopy, "abc", "", 1), stops: "holds 0"},
		"twice":                        {states: []string{done}, copies: goodCopy + "," + goodCopy, stops: "holds 2"},
		"nightly backup without files": {schedule: strings.Replace(goodSchedule, "true", "false", 1), states: []string{done}, stops: "as expected"},
	} {
		t.Run(name, func(t *testing.T) {
			v := &velero{t: t, schedule: goodSchedule, states: test.states, copies: goodCopy, clock: time.Date(2026, 12, 30, 18, 0, 0, 0, time.UTC)}
			if test.schedule != "" {
				v.schedule = test.schedule
			}
			if test.copies != "" {
				v.copies = test.copies
			}
			out, err := v.run()
			if test.stops == "" && (err != nil || !strings.HasPrefix(out, "COPIED ")) {
				t.Fatalf("did not copy: %v, %q", err, out)
			}
			if test.stops != "" && (err == nil || !strings.Contains(err.Error(), test.stops) || out != "") {
				t.Fatalf("error %v and output %q, want %q", err, out, test.stops)
			}
		})
	}
}

// The copy follows the rules of the nightly backup, for mail only, and is never taken for one.
func TestCopyMailFollowsTheNightlyBackup(t *testing.T) {
	v := &velero{t: t, schedule: goodSchedule, states: []string{`{"phase":"Completed"}`}, copies: goodCopy, clock: time.Date(2026, 12, 30, 18, 0, 0, 0, time.UTC)}
	if _, err := v.run(); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(v.created)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"apiVersion":"velero.io/v1","kind":"Backup","metadata":{"name":"mail-copy-20261230180000","namespace":"velero"},` +
		`"spec":{"defaultVolumesToFsBackup":true,"includedNamespaces":["private-mail"],` +
		`"resourcePolicy":{"kind":"configmap","name":"velero-daily-volume-policies"},"storageLocation":"default","ttl":"336h0m0s"}}`
	if string(got) != want {
		t.Fatalf("created %s\nwant    %s", got, want)
	}
}
