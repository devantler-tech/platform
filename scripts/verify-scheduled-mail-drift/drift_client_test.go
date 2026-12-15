package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDriftLookupReadsOnlyTheExerciseRegistration(t *testing.T) {
	const exercise = "mail-drift-exercise-12345-12abcd3456abcd78"
	const expiry = "2026-12-13T16:42:00Z"
	const image = "fixture-image"
	const pod = `{
		"metadata":{
			"name":"private-mail-0","namespace":"private-mail","uid":"10000000-0000-0000-0000-000000000001",
			"ownerReferences":[{"apiVersion":"apps/v1","kind":"StatefulSet","name":"private-mail",
				"uid":"20000000-0000-0000-0000-000000000002","controller":true}]
		},
		"spec":{"containers":[{
			"name":"private-mail","image":"fixture-image","command":["/usr/local/bin/stalwart"],
			"args":["--config","/etc/stalwart/config.json"],
			"env":[{"name":"STALWART_PUBLIC_URL","value":"https://stalwart.platform.devantler.tech"}]
		}]},
		"status":{"containerStatuses":[{
			"name":"private-mail","ready":true,"containerID":"fixture-container","imageID":"fixture-image-id",
			"state":{"running":{"startedAt":"2026-12-13T15:00:00Z"}}
		}]}
	}`
	run := func(context.Context, ...string) ([]byte, error) { return []byte(pod), nil }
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
			client.send = func(_ context.Context, input []byte, _ ...string) ([]byte, error) {
				_, curlData, found := strings.Cut(strings.TrimSpace(string(input)), "\ndata = ")
				data, err := strconv.Unquote(curlData)
				if !found || err != nil {
					t.Fatal("expected a JMAP body in the curl input")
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
