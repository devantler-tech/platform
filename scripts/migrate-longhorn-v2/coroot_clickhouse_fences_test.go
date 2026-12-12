package main

import (
	"strings"
	"testing"
)

func TestCorootClickHouseFencesScopeTheCopyAndReplacement(t *testing.T) {
	record, _, _, _ := clickHouseRebindFixture()
	pod, claim, err := corootClickHouseFences(record, "system:serviceaccount:fixture:storage-runner")
	if err != nil {
		t.Fatal(err)
	}
	check := func(policy object, terms ...string) {
		t.Helper()
		if text(policy, "metadata", "annotations", corootClickHouseCopyOwner) != record.Run+":"+record.Source ||
			text(policy, "spec", "failurePolicy") != "Fail" {
			t.Fatal("the fence must be owned and fail closed")
		}
		matches, _ := value(policy, "spec", "matchConditions").([]any)
		rules, _ := value(policy, "spec", "validations").([]any)
		if len(matches) != 1 || len(rules) != 1 ||
			text(matches[0].(object), "expression") != `request.namespace == "observability"` {
			t.Fatal("the policy must be scoped to the existing namespace")
		}
		expression := text(rules[0].(object), "expression")
		for _, term := range terms {
			if !strings.Contains(expression, term) {
				t.Fatalf("the fence omitted the required input %q", term)
			}
		}
	}
	check(pod, record.OriginalClaim.Name, corootClickHouseController+"-0", corootClickHouseCopyPrefix+record.Run,
		"system:serviceaccount:fixture:storage-runner", "v.persistentVolumeClaim.readOnly")
	check(claim, record.OriginalClaim.Name, record.DestinationPV.Name, "longhorn-v2", "!has(object.spec.dataSourceRef)")
	record.OriginalClaim.Name = "unrelated"
	if _, _, err := corootClickHouseFences(record, "system:serviceaccount:fixture:storage-runner"); err == nil {
		t.Fatal("the fence must reject a claim outside the selected ClickHouse shard")
	}
}
