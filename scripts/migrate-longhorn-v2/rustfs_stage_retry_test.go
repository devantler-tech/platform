package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRustFSStageProbeRetriesTransportFailure(t *testing.T) {
	oldPoll := readinessPoll
	readinessPoll = time.Millisecond
	t.Cleanup(func() { readinessPoll = oldPoll })
	record := rustFSStageFixture()
	record.Probe = benchmarkResource{Name: record.probeName(), Namespace: rustFSNamespace, UID: rustFSFixtureUID(12)}
	record.ProbeRun = record.AttemptRun
	foreign := rustFSStageProbe(record)
	meta := valueObject(foreign, "metadata")
	meta["uid"], meta["resourceVersion"] = rustFSFixtureUID(13), "37"

	reads := 0
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if data != nil || program != "kubectl" || strings.Join(args[2:], " ") !=
			"get pod "+record.Probe.Name+" --output=json --namespace=ate-system --ignore-not-found" {
			t.Fatalf("unexpected probe read: %s %v", program, args)
		}
		reads++
		if reads == 1 {
			return nil, errors.New("temporary API transport failure")
		}
		return json.Marshal(foreign)
	}}
	_, _, err := c.proveRustFSStageProbe(t.Context(), record, nil)
	if reads != 2 || !errors.Is(err, errReadinessTerminal) || !errors.Is(err, errRustFSStage) {
		t.Fatalf("the waiter should retry transport and refuse the newly observed foreign identity: reads=%d err=%v", reads, err)
	}
}

func TestRustFSStageResetsOnlyTheSameUnscheduledPriorProbe(t *testing.T) {
	for _, test := range []struct {
		name      string
		current   bool
		phase     string
		assigned  bool
		foreign   bool
		conflict  bool
		wantWrite bool
		wantError bool
	}{
		{name: "own earlier unscheduled probe", phase: "Pending", wantWrite: true},
		{name: "current attempt", current: true, phase: "Pending", wantError: true},
		{name: "scheduled probe", phase: "Pending", assigned: true, wantError: true},
		{name: "foreign probe", phase: "Pending", foreign: true, wantError: true},
		{name: "probe scheduled between read and delete", phase: "Pending", conflict: true, wantWrite: true, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := rustFSStageFixture()
			record.Probe = benchmarkResource{Name: record.probeName(), Namespace: rustFSNamespace, UID: rustFSFixtureUID(12)}
			record.ProbeRun = record.AttemptRun
			if !test.current {
				record.AttemptRun = "12345678902"
				record.AttemptSource = strings.Repeat("b", 40)
			}
			pod := rustFSStageProbe(record)
			meta := valueObject(pod, "metadata")
			meta["uid"], meta["resourceVersion"] = record.Probe.UID, "37"
			if test.foreign {
				meta["uid"] = rustFSFixtureUID(13)
			}
			if test.assigned {
				valueObject(pod, "spec")["nodeName"] = record.Node
			}
			pod["status"] = object{"phase": test.phase}
			node := rustFSObject("v1", "Node", "", record.Node, 18, nil, nil)
			valueObject(node, "metadata")["labels"] = object{"kubernetes.io/hostname": record.Node}

			var writes int
			c := client{context: "admin@prod", run: func(_ context.Context, body []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(record.AttemptSource + "\trefs/heads/main\n"), nil
				}
				if program != "kubectl" || len(args) < 3 {
					t.Fatalf("unexpected program: %s %v", program, args)
				}
				switch strings.Join(args[2:], " ") {
				case "get pod " + record.Probe.Name + " --output=json --namespace=ate-system --ignore-not-found":
					if writes == 0 {
						return json.Marshal(pod)
					}
					return nil, nil
				case "get node " + record.Node + " --output=json":
					return json.Marshal(node)
				case "delete --raw=/api/v1/namespaces/ate-system/pods/" + record.Probe.Name + " --filename=/dev/stdin":
					writes++
					var opts object
					if json.Unmarshal(body, &opts) != nil || text(opts, "preconditions", "uid") != record.Probe.UID ||
						text(opts, "preconditions", "resourceVersion") != "37" {
						t.Fatal("reset must bind the still-unscheduled Pod version, without retrying a possible scheduling race")
					}
					if test.conflict {
						return nil, errConflict
					}
					return []byte("{}"), nil
				default:
					t.Fatalf("unexpected reset command: %s %v", program, args)
					return nil, errors.New("unreachable")
				}
			}}
			err := c.resetRustFSUnscheduledProbe(t.Context(), record)
			if (err != nil) != test.wantError || writes > 1 || (writes == 1) != test.wantWrite {
				t.Fatalf("reset outcome mismatch: writes=%d err=%v", writes, err)
			}
		})
	}
}
