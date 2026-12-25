package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/platform/internal/maildrift"
)

func TestDriftWriterRequiresServingOnlyMemoryMount(t *testing.T) {
	mount := fmt.Appendf(nil, "{\"name\":%q,\"mountPath\":%q,\"readOnly\":true}",
		maildrift.WriterVolume, maildrift.WriterDir)
	memory := fmt.Appendf(nil, "{\"name\":%q,\"emptyDir\":{\"medium\":\"Memory\",\"sizeLimit\":\"1Mi\"}}",
		maildrift.WriterVolume)
	for _, trial := range []struct {
		name        string
		mount       json.RawMessage
		volume      json.RawMessage
		sidecarUses bool
		hostNetwork bool
		want        bool
	}{
		{name: "serving only", mount: mount, volume: memory, want: true},
		{name: "persistent volume", mount: mount, volume: fmt.Appendf(nil, "{\"name\":%q,\"emptyDir\":{}}", maildrift.WriterVolume)},
		{name: "sidecar", mount: mount, volume: memory, sidecarUses: true},
		{name: "host network", mount: mount, volume: memory, hostNetwork: true},
		{name: "writable serving mount", mount: fmt.Appendf(nil, "{\"name\":%q,\"mountPath\":%q}",
			maildrift.WriterVolume, maildrift.WriterDir), volume: memory},
		{name: "subpath", mount: fmt.Appendf(nil, "{\"name\":%q,\"mountPath\":%q,\"readOnly\":true,\"subPath\":\"other\"}",
			maildrift.WriterVolume, maildrift.WriterDir), volume: memory},
	} {
		t.Run(trial.name, func(t *testing.T) {
			var observed pod
			observed.Spec.HostNetwork = trial.hostNetwork
			observed.Spec.Volumes = []json.RawMessage{trial.volume}
			observed.Spec.Containers = []container{{Name: "private-mail", VolumeMounts: []json.RawMessage{trial.mount}}}
			if trial.sidecarUses {
				observed.Spec.Containers = append(observed.Spec.Containers,
					container{Name: "other", VolumeMounts: []json.RawMessage{trial.mount}})
			}
			if hasStagedDriftWriter(observed) != trial.want {
				t.Fatal("unexpected serving writer binding")
			}
		})
	}
}

const fixtureDriftImage = "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func fixtureDriftPod(imageID string) []byte {
	return fmt.Appendf(nil, `{
		"metadata":{
			"name":"private-mail-0","namespace":"private-mail","uid":"10000000-0000-0000-0000-000000000001",
			"ownerReferences":[{"apiVersion":"apps/v1","kind":"StatefulSet","name":"private-mail",
				"uid":"20000000-0000-0000-0000-000000000002","controller":true}]
		},
		"spec":{
		  "initContainers":[{"name":"configure","env":[{"name":%q,"value":"2026-12-13T16:50:00Z"}]}],
		  "volumes":[{"name":%q,"emptyDir":{"medium":"Memory","sizeLimit":"1Mi"}}],
		  "containers":[{
			"name":"private-mail","image":%q,"command":["/usr/local/bin/stalwart"],
			"args":["--config","/etc/stalwart/config.json"],
			"env":[{"name":"STALWART_PUBLIC_URL","value":"https://stalwart.platform.devantler.tech"}],
			"volumeMounts":[{"name":%q,"mountPath":%q,"readOnly":true}]
		}]},
		"status":{"containerStatuses":[{
			"name":"private-mail","ready":true,"containerID":"fixture-container","imageID":%q,
			"state":{"running":{"startedAt":"2026-12-13T15:00:00Z"}}
		}]}
	}`, maildrift.WriterUntilEnv, maildrift.WriterVolume, fixtureDriftImage,
		maildrift.WriterVolume, maildrift.WriterDir, imageID)
}

func TestDriftPodRequiresThePinnedRunningImage(t *testing.T) {
	for _, trial := range []struct {
		name, imageID string
		want          bool
	}{
		{name: "serving digest", imageID: fixtureDriftImage, want: true},
		{name: "docker pullable reference", imageID: "docker-pullable://" + fixtureDriftImage, want: true},
		{name: "different digest", imageID: fixtureDriftImage[:len(fixtureDriftImage)-1] + "b"},
		{name: "different repository", imageID: strings.Replace(fixtureDriftImage, "platform-private-mail-bootstrap-candidate", "other", 1)},
		{name: "missing running image"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			run := func(context.Context, ...string) ([]byte, error) { return fixtureDriftPod(trial.imageID), nil }
			if _, err := readDriftPod(t.Context(), run, fixtureDriftImage); (err == nil) != trial.want {
				t.Fatalf("unexpected serving image verification result: %v", err)
			}
		})
	}
}

func TestDriftLookupReadsOnlyTheExerciseRegistration(t *testing.T) {
	const exercise = "mail-drift-exercise-12345-12abcd3456abcd78"
	const expiry = "2026-12-13T16:42:00Z"
	const image = fixtureDriftImage
	run := func(context.Context, ...string) ([]byte, error) { return fixtureDriftPod(image), nil }
	binding, err := readDriftPod(t.Context(), run, image)
	if err != nil {
		t.Fatal(err)
	}
	expiresAt, err := time.Parse(time.RFC3339, expiry)
	if err != nil {
		t.Fatal(err)
	}
	matching := fmt.Sprintf(`{"id":"fixture","clientId":%q,"description":%q,"expiresAt":%q}`,
		exercise, driftRegistrationDescription, expiry)
	for _, trial := range []struct {
		name, query, list, want string
		wantErr                 bool
	}{
		{name: "absent", query: `{"total":0,"ids":[]}`, list: `[]`},
		{name: "matching", query: `{"total":1,"ids":["fixture"]}`, list: "[" + matching + "]", want: "fixture"},
		{name: "foreign client", query: `{"total":1,"ids":["fixture"]}`,
			list: "[" + strings.Replace(matching, exercise, "persistent-fixture", 1) + "]", wantErr: true},
		{name: "foreign id", query: `{"total":1,"ids":["other"]}`, list: "[" + matching + "]", wantErr: true},
		{name: "ambiguous", query: `{"total":2,"ids":["fixture","other"]}`, list: "[" + matching + "]", wantErr: true},
		{name: "unexpected credential", query: `{"total":1,"ids":["fixture"]}`,
			list: "[" + strings.TrimSuffix(matching, "}") + `,"secret":"synthetic"}]`, wantErr: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			client := driftJMAP{run: run, image: image, binding: binding, clientID: exercise, expiresAt: expiresAt}
			client.send = func(_ context.Context, input []byte, args ...string) ([]byte, error) {
				curlData, found := strings.CutPrefix(strings.TrimSpace(string(input)), "data = ")
				data, err := strconv.Unquote(curlData)
				if !found || err != nil || !slices.Contains(args, maildrift.WriterConfig) {
					t.Fatal("expected only the JMAP body over stdin and the pod writer configuration")
				}
				var request struct{ MethodCalls [][]json.RawMessage }
				if json.Unmarshal([]byte(data), &request) != nil || len(request.MethodCalls) != 2 {
					t.Fatal("expected one linked query and get")
				}
				query, get := request.MethodCalls[0], request.MethodCalls[1]
				if len(query) != 3 || len(get) != 3 || string(query[0]) != `"x:OAuthClient/query"` ||
					string(get[0]) != `"x:OAuthClient/get"` {
					t.Fatal("unexpected OAuth lookup")
				}
				var filter struct {
					Filter         map[string]string
					Limit          int
					CalculateTotal bool
				}
				var getArgs struct {
					IDs struct{ ResultOf, Name, Path string } `json:"#ids"`
				}
				if json.Unmarshal(query[1], &filter) != nil || len(filter.Filter) != 1 ||
					filter.Filter["clientId"] != exercise || filter.Limit != 2 || !filter.CalculateTotal ||
					json.Unmarshal(get[1], &getArgs) != nil || getArgs.IDs.ResultOf != "ids" ||
					getArgs.IDs.Name != "x:OAuthClient/query" || getArgs.IDs.Path != "/ids" {
					t.Fatal("OAuth lookup was not limited to this exercise")
				}
				return fmt.Appendf(nil, `{"methodResponses":[["x:OAuthClient/query",%s,"ids"],
					["x:OAuthClient/get",{"list":%s},"clients"]]}`, trial.query, trial.list), nil
			}
			got, err := client.load(t.Context())
			if (err != nil) != trial.wantErr || got != trial.want {
				t.Fatalf("load returned %q, %v", got, err)
			}
		})
	}
}
