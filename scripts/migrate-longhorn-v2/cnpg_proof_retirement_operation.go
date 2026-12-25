package main

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

const (
	observeCNPGProofRetirementOperation = "observe-cnpg-proof-retirement"
	retireCNPGProofOperation            = "retire-cnpg-proof"
)

func authorizeCNPGProofRetirement(getenv func(string) string, operation string) (string, string, error) {
	target := getenv("LONGHORN_V2_DATABASE")
	refused := errors.New("the exact database proof retirement dispatch or observation is required")
	switch target {
	case "customer-identity-db", "umami-db", "wedding-db":
	default:
		return "", "", refused
	}
	if getenv("LONGHORN_V2_OPERATION") != operation || getenv("LONGHORN_V2_NODE") != "" {
		return "", "", refused
	}
	confirmation := operation + ":" + target
	var digest string
	switch operation {
	case observeCNPGProofRetirementOperation:
	case retireCNPGProofOperation:
		var ok bool
		digest, ok = strings.CutPrefix(getenv("LONGHORN_V2_CONFIRM"), confirmation+":")
		if !ok || !seedSHA256.MatchString(digest) {
			return "", "", refused
		}
		confirmation += ":" + digest
	default:
		return "", "", refused
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return "", "", err
	}
	return target, digest, nil
}

var cnpgProofRetirementRunRead = regexp.MustCompile(`^repos/devantler-tech/platform/actions/runs/[1-9][0-9]{0,18}/attempts/1$`)

func cnpgProofRetirementReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	var allowed bool
	switch program {
	case "git":
		allowed = runtimeObservationReadAllowed(program, args...)
	case "gh":
		allowed = len(args) == 2 && args[0] == "api" && cnpgProofRetirementRunRead.MatchString(args[1])
	case "kubectl":
		allowed = len(args) >= 5 && args[0] == "--context=admin@prod" && args[1] == "--request-timeout=20s" && args[2] == "get"
		for _, arg := range args[3:] {
			if strings.HasPrefix(arg, "-") && arg != "--output=json" && arg != "--output=name" &&
				arg != "--all-namespaces" && arg != "--ignore-not-found" && !strings.HasPrefix(arg, "--namespace=") {
				allowed = false
			}
		}
	}
	if input != nil || !allowed || !commandContextActive(ctx) {
		return nil, errors.New("database proof retirement observation permits only source, workflow and Kubernetes reads")
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func observeCNPGProofRetirement(ctx context.Context, c client, target, source, run string) (string, string, error) {
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return "", "", err
	}
	scope, err := readCNPGProofRetirementScope(ctx, c, target, run)
	if err != nil {
		return "", "", err
	}
	cm, progress, err := readCNPGProofRetirementJournal(ctx, c, scope)
	if err != nil {
		return "", "", err
	}
	phase := progress.Phase
	if cm == nil {
		if err := verifyCNPGProofBeforeHibernation(ctx, c, scope.record); err != nil {
			return "", "", err
		}
		phase = "eligible"
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return "", "", err
	}
	return scope.digest, phase, nil
}
