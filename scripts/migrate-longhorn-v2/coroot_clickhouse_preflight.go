package main

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
)

const corootClickHouseBudgetName = "coroot-clickhouse"

var errCorootClickHouseBudget = errors.New("the ClickHouse disruption budget does not protect the exact serving cohort")
var errCorootClickHouseCopySpace = errors.New("the ClickHouse destination lacks verified space for the original filesystem")

func readCorootClickHouseUsedBytes(ctx context.Context, c client, member corootClickHouseSource,
	controller benchmarkResource, revision string) (int64, error) {
	if c.context != "admin@prod" {
		return 0, errCorootClickHouseCopySpace
	}
	stable := func() bool {
		pod, err := c.get(ctx, "pod", corootClickHouseNamespace, member.Pod.Name, false)
		if err != nil || !corootClickHousePodUsesSource(pod, controller, revision, member.Pod.Name, member.Volume.Claim) ||
			benchmarkIdentity(pod) != member.Pod || text(pod, "spec", "nodeName") != member.Node {
			return false
		}
		process, ready := corootClickHouseContainerProcess(pod)
		return ready && process == member.Process
	}
	if !stable() {
		return 0, errCorootClickHouseCopySpace
	}
	// Report capacity only. Query the actual running member's root filesystem
	// mount, without enumerating ClickHouse data or reporting device names.
	out, err := c.kubectl(ctx, nil, "exec", member.Pod.Name, "--namespace="+corootClickHouseNamespace,
		"--container="+corootClickHouseContainer, "--pod-running-timeout=10s", "--",
		"env", "LC_ALL=C", "df", "--block-size=1", "--output=used", "--", "/var/lib/clickhouse")
	if err != nil || !stable() {
		return 0, errCorootClickHouseCopySpace
	}
	return parseCorootClickHouseUsedBytes(string(out))
}

func parseCorootClickHouseUsedBytes(raw string) (int64, error) {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) != 2 || strings.TrimSpace(lines[0]) != "Used" {
		return 0, errCorootClickHouseCopySpace
	}
	used, err := strconv.ParseInt(strings.TrimSpace(lines[1]), 10, 64)
	if err != nil || used <= 0 || used > int64(35*recoveryGiB) {
		return 0, errCorootClickHouseCopySpace
	}
	return used, nil
}

func readCorootClickHouseBudget(ctx context.Context, c client, sources corootClickHouseSourceSet) (benchmarkResource, error) {
	budget, err := c.get(ctx, "poddisruptionbudget", corootClickHouseNamespace, corootClickHouseBudgetName, false)
	if err != nil {
		return benchmarkResource{}, err
	}
	pods, err := c.list(ctx, "pods", corootClickHouseNamespace)
	if err != nil {
		return benchmarkResource{}, err
	}
	if !corootClickHouseBudgetProtectsMembers(budget, pods, sources) {
		return benchmarkResource{}, errCorootClickHouseBudget
	}
	return benchmarkIdentity(budget), nil
}

func corootClickHouseBudgetProtectsMembers(budget object, pods []object, sources corootClickHouseSourceSet) bool {
	selector := object{
		"app.kubernetes.io/component":  "clickhouse",
		"app.kubernetes.io/managed-by": "coroot-operator",
		"app.kubernetes.io/part-of":    "coroot",
	}
	generation, known := value(budget, "metadata", "generation").(float64)
	if !recoveredNativeObject(budget, "policy/v1", "PodDisruptionBudget", corootClickHouseNamespace) ||
		text(budget, "metadata", "name") != corootClickHouseBudgetName || !known || generation < 1 ||
		!reflect.DeepEqual(value(budget, "spec", "selector"), object{"matchLabels": selector}) ||
		value(budget, "spec", "maxUnavailable") != float64(1) ||
		value(budget, "status", "observedGeneration") != generation ||
		value(budget, "status", "expectedPods") != float64(len(sources.Members)) ||
		value(budget, "status", "currentHealthy") != float64(len(sources.Members)) ||
		value(budget, "status", "desiredHealthy") != float64(len(sources.Members)-1) ||
		value(budget, "status", "disruptionsAllowed") != float64(1) ||
		!absentOrEmptyMap(value(budget, "status", "disruptedPods")) ||
		!conditionsTrue(valueObject(budget, "status"), "DisruptionAllowed") {
		return false
	}
	expected := map[benchmarkResource]bool{}
	for _, source := range sources.Members {
		expected[source.Pod] = true
	}
	for _, pod := range pods {
		if value(pod, "metadata", "labels", "app.kubernetes.io/component") != selector["app.kubernetes.io/component"] ||
			value(pod, "metadata", "labels", "app.kubernetes.io/managed-by") != selector["app.kubernetes.io/managed-by"] ||
			value(pod, "metadata", "labels", "app.kubernetes.io/part-of") != selector["app.kubernetes.io/part-of"] {
			continue
		}
		id := benchmarkIdentity(pod)
		if !expected[id] || !recoveredNativeObject(pod, "v1", "Pod", corootClickHouseNamespace) ||
			text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) {
			return false
		}
		delete(expected, id)
	}
	return len(expected) == 0
}
