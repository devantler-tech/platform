package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestReleasedV1ArchiveInitializerRetriesOnlyItsOwnTerminalPod(t *testing.T) {
	const oldUID = "a61cc896-ab5f-498f-b1fc-b55febb32b66"
	const newUID = "62136f91-2439-4c20-99e9-c91ece6cd9de"
	source := strings.Repeat("a", 40)
	a, err := newReleasedV1ArchiveAssets("123", source, "prod-worker-1", "2Gi")
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name, phase, expectedUID string
		foreign, otherConsumer   bool
		wantReplacement          bool
	}{
		{name: "running", phase: "Running", expectedUID: oldUID},
		{name: "previous success", phase: "Succeeded", expectedUID: newUID, wantReplacement: true},
		{name: "previous failure", phase: "Failed", expectedUID: newUID, wantReplacement: true},
		{name: "foreign terminal pod", phase: "Succeeded", foreign: true},
		{name: "additional consumer", phase: "Failed", otherConsumer: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			pod := a.initializePod()
			valueObject(pod, "metadata")["uid"] = oldUID
			valueObject(pod, "metadata")["resourceVersion"] = "51"
			pod["status"] = object{"phase": scenario.phase}
			if scenario.foreign {
				valueObject(pod, "metadata", "annotations")[releasedV1ArchiveOwner] = "some-other-run"
			}
			deletes, creates := 0, 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(source + "\trefs/heads/main\n"), nil
				}
				switch args[2] {
				case "get":
					if args[3] == "pods" {
						pods := []object{pod}
						if scenario.otherConsumer {
							pods = append(pods, a.copyPod())
						}
						return json.Marshal(object{"items": pods})
					}
					if args[3] == "pod" && args[4] == "initialize-archive-destination" {
						if pod == nil {
							return nil, nil
						}
						return json.Marshal(pod)
					}
				case "delete":
					deletes++
					var options object
					if json.Unmarshal(data, &options) != nil ||
						text(options, "preconditions", "uid") != oldUID ||
						text(options, "preconditions", "resourceVersion") != "51" ||
						args[3] != "--raw=/api/v1/namespaces/"+a.scope()+"/pods/initialize-archive-destination" {
						t.Fatal("initializer deletion did not protect its exact API identity")
					}
					pod = nil
					return nil, nil
				case "create":
					creates++
					if pod != nil {
						t.Fatal("replacement initializer was created before the original was gone")
					}
					if err := json.Unmarshal(data, &pod); err != nil {
						t.Fatal(err)
					}
					valueObject(pod, "metadata")["uid"] = newUID
					valueObject(pod, "metadata")["resourceVersion"] = "53"
					pod["status"] = object{"phase": "Pending"}
					return json.Marshal(pod)
				}
				t.Fatalf("unexpected initializer API command %v", args)
				return nil, nil
			}}
			seen, err := c.ensureReleasedV1ArchiveInitializer(t.Context(), source, a)
			if scenario.expectedUID == "" {
				if err == nil || seen != nil {
					t.Fatal("an unsafe initializer was accepted")
				}
			} else if err != nil || benchmarkIdentity(seen).UID != scenario.expectedUID {
				t.Fatalf("initializer identity was not rebound: %v", err)
			}
			if scenario.wantReplacement && (deletes != 1 || creates != 1) ||
				!scenario.wantReplacement && (deletes != 0 || creates != 0) {
				t.Fatalf("unexpected initializer writes: %d deletes, %d creates", deletes, creates)
			}
		})
	}
}
