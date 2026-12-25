package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestClickHouseEvictionRechecksTheNativeProcessAndVersion(t *testing.T) {
	member := clickHousePlanFixture().Members[0]
	source := strings.Repeat("a", 40)
	pod := object{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": object{
			"name": member.Pod.Name, "namespace": member.Pod.Namespace, "uid": member.Pod.UID,
			"resourceVersion": "41", "finalizers": []any{corootClickHouseCopyFinalizer},
		},
		"spec": object{"nodeName": member.Node},
		"status": object{"containerStatuses": []any{object{
			"name": corootClickHouseContainer, "containerID": member.Process.Container, "imageID": corootClickHouseImage,
			"restartCount": float64(member.Process.Restarts), "ready": true,
			"state": object{"running": object{"startedAt": member.Process.StartedAt}},
		}}},
	}
	var requests []object
	c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
		if program == "git" {
			return []byte(source + "\trefs/heads/main\n"), nil
		}
		if program != "kubectl" || len(args) < 4 || args[0] != "--context=admin@prod" {
			t.Fatalf("unexpected command %s %v", program, args)
		}
		switch args[2] {
		case "get":
			return json.Marshal(pod)
		case "create":
			if args[3] != "--raw=/api/v1/namespaces/observability/pods/"+member.Pod.Name+"/eviction" {
				t.Fatal("the request must use the exact member eviction API")
			}
			var request object
			if err := json.Unmarshal(input, &request); err != nil {
				t.Fatal(err)
			}
			requests = append(requests, request)
			return nil, nil
		default:
			t.Fatalf("unexpected Kubernetes verb %s", args[2])
			return nil, nil
		}
	}}
	if err := requestCorootClickHouseEviction(t.Context(), c, source, member, true); err != nil {
		t.Fatal(err)
	}
	valueObject(pod, "metadata")["resourceVersion"] = "42"
	if err := requestCorootClickHouseEviction(t.Context(), c, source, member, false); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 || value(requests[0], "deleteOptions", "dryRun").([]any)[0] != "All" ||
		value(requests[1], "deleteOptions", "dryRun") != nil {
		t.Fatal("only the first request must be a Kubernetes dry-run")
	}
	if text(requests[1], "deleteOptions", "preconditions", "resourceVersion") != "42" ||
		text(requests[1], "deleteOptions", "preconditions", "uid") != member.Pod.UID ||
		value(requests[1], "deleteOptions", "gracePeriodSeconds") != float64(155) {
		t.Fatal("the live request must use refreshed preconditions and full shutdown grace")
	}
	observed := value(pod, "status", "containerStatuses").([]any)[0].(object)
	observed["restartCount"] = float64(member.Process.Restarts + 1)
	if err := requestCorootClickHouseEviction(t.Context(), c, source, member, false); err == nil || len(requests) != 2 {
		t.Fatal("a replacement process must stop the procedure before any eviction")
	}
}
