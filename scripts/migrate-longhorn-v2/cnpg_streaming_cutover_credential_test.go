package main

import (
	"context"
	"strings"
	"testing"
)

func TestDatabaseMemberReplacementRefusesWithoutProviderCredential(t *testing.T) {
	const run, source = "52550222760", "21cd26c7b9fb2c28fbde9a9245c4d35fce85cec6"
	const journal, pod = "55000000-0000-4000-8000-000000000001", "55000000-0000-4000-8000-000000000002"
	for operation, confirm := range map[string]string{
		replaceCNPGV1StandbyOperation: ":substrate-db-2:substrate-db-3",
		resumeCNPGV1StandbyOperation:  ":substrate-db-2:" + run + ":" + source + ":" + journal,
		recoverCNPGV1StandbyOperation: ":substrate-db-2:" + run + ":" + source + ":" + journal + ":" + run + ":" + source + ":" + pod,
	} {
		t.Run(operation, func(t *testing.T) {
			env := map[string]string{
				"LONGHORN_V2_OPERATION": operation, "LONGHORN_V2_DATABASE": "substrate-db", "LONGHORN_V2_CONFIRM": operation + confirm,
				"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_REF": "refs/heads/main",
				"RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_SHA": streamingCutoverSource, "GITHUB_RUN_ID": "52560000000", "GITHUB_RUN_ATTEMPT": "1",
			}
			if _, err := authorizeCNPGStreamingCutover(func(name string) string { return env[name] }, operation); err != nil {
				t.Fatal("the fixture is not an authorized request:", err)
			}
			calls := 0
			c := client{context: "admin@prod", run: func(context.Context, []byte, string, ...string) ([]byte, error) {
				calls++
				return nil, context.Canceled
			}}
			for _, token := range []string{"", " \n"} {
				env["HCLOUD_TOKEN"] = token
				err := runCNPGStreamingCutover(context.Background(), c, func(name string) string { return env[name] }, operation)
				if err == nil || !strings.Contains(err.Error(), "provider credential") || calls != 0 {
					t.Fatalf("the step went on without the provider credential: calls=%d err=%v", calls, err)
				}
			}
			env["HCLOUD_TOKEN"] = "fixture-only"
			if err := runCNPGStreamingCutover(context.Background(), c, func(name string) string { return env[name] }, operation); err == nil || calls == 0 {
				t.Fatalf("the step did not go on with the provider credential: calls=%d err=%v", calls, err)
			}
		})
	}
}
