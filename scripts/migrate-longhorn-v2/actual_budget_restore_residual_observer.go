package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const observeActualBudgetResidualOperation = "observe-actual-budget-v2-residual"

var (
	actualBudgetResidualRunPath   = regexp.MustCompile(`^repos/devantler-tech/platform/actions/runs/[1-9][0-9]{0,18}(/attempts/1(/jobs\?per_page=100)?)?$`)
	actualBudgetResidualLogPath   = regexp.MustCompile(`^repos/devantler-tech/platform/actions/jobs/[1-9][0-9]{0,18}/logs$`)
	actualBudgetResidualNamespace = regexp.MustCompile(`^--namespace=actual-budget-recovery-[1-9][0-9]{0,18}$`)
)

func authorizeActualBudgetResidualObservation(getenv func(string) string) (string, string, error) {
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	parts := strings.Split(confirmation, ":")
	if getenv("LONGHORN_V2_OPERATION") != observeActualBudgetResidualOperation || getenv("LONGHORN_V2_NODE") != "" ||
		getenv("LONGHORN_V2_DATABASE") != "" || len(parts) != 3 || parts[0] != observeActualBudgetResidualOperation ||
		!validBenchmarkOwner(parts[1], parts[2]) || parts[1] == getenv("GITHUB_RUN_ID") {
		return "", "", errActualBudgetResidual
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return "", "", err
	}
	return parts[1], parts[2], nil
}

func observeActualBudgetResidual(ctx context.Context, getenv func(string) string) (string, error) {
	prior, previousSource, err := authorizeActualBudgetResidualObservation(getenv)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	c := client{context: "admin@prod", run: actualBudgetResidualReadCommand}
	source := getenv("GITHUB_SHA")
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return "", err
	}
	before, err := readActualBudgetResidualStorage(ctx, c, prior, previousSource)
	if err != nil {
		return "", err
	}
	after, err := readActualBudgetResidualStorage(ctx, c, prior, previousSource)
	if err != nil || before != after || !commandContextActive(ctx) {
		return "", errors.Join(err, errActualBudgetResidual)
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return "", err
	}
	digest, err := keeperTemplateSHA(after)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("ACTUAL_BUDGET_V2_RESIDUAL=OBSERVED prior=%s digest=%s capacityGiB=10 replicas=3 writes=0", prior, digest), nil
}

func actualBudgetResidualReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil || !actualBudgetResidualReadAllowed(program, args...) || !commandContextActive(ctx) {
		return nil, errActualBudgetResidual
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func actualBudgetResidualReadAllowed(program string, args ...string) bool {
	switch program {
	case "git":
		return inventoryReadAllowed(program, args...)
	case "gh":
		if len(args) == 2 && args[0] == "api" {
			return args[1] == "--help" || actualBudgetResidualRunPath.MatchString(args[1]) || actualBudgetResidualLogPath.MatchString(args[1])
		}
		return len(args) == 3 && args[0] == "api" && args[1] == "--allow-escape-sequences" && actualBudgetResidualLogPath.MatchString(args[2])
	case "kubectl":
		if len(args) < 5 || !slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) ||
			!slices.Contains([]string{"namespace", "pod", "pods", "persistentvolumeclaim", "persistentvolumeclaims", "persistentvolume", "persistentvolumes",
				"volumes.longhorn.io", "engines.longhorn.io", "replicas.longhorn.io", "volumeattachments.storage.k8s.io", "volumeattachments.longhorn.io",
				"restores.velero.io", "podvolumerestores.velero.io", "datadownloads.velero.io"}, args[3]) {
			return false
		}
		if args[3] == "persistentvolumeclaims" && slices.Equal(args[4:], []string{"--output=json", "--all-namespaces"}) {
			return true
		}
		return actualBudgetResidualKubeFlags(args[4:])
	default:
		return false
	}
}

func actualBudgetResidualKubeFlags(args []string) bool {
	if kubeName.MatchString(args[0]) {
		args = args[1:]
	}
	if len(args) == 0 || args[0] != "--output=json" {
		return false
	}
	args = args[1:]
	if len(args) != 0 && (actualBudgetResidualNamespace.MatchString(args[0]) ||
		slices.Contains([]string{"--namespace=actual-budget", "--namespace=velero", "--namespace=longhorn-system"}, args[0])) {
		args = args[1:]
	}
	return len(args) == 0 || slices.Equal(args, []string{"--ignore-not-found"})
}
