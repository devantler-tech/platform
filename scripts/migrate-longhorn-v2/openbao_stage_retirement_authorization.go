package main

import "strings"

const openBaoStageRetirementOperation = "retire-openbao-stage"

type openBaoStageRetirementInput struct {
	member, archivedRun string
	disk                int
}

func authorizeOpenBaoStageRetirement(getenv func(string) string) (openBaoStageRetirementInput, error) {
	var zero openBaoStageRetirementInput
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(confirmation, ":")
	if getenv("LONGHORN_V2_OPERATION") != openBaoStageRetirementOperation || getenv("LONGHORN_V2_NODE") != "" ||
		getenv("LONGHORN_V2_DATABASE") != "" || len(fields) != 4 || fields[0] != openBaoStageRetirementOperation ||
		!knownOpenBaoMember(fields[1]) || !validBenchmarkOwner(fields[2], getenv("GITHUB_SHA")) || fields[2] == getenv("GITHUB_RUN_ID") {
		return zero, errOpenBaoProviderStorage
	}
	disk := 0
	switch fields[3] {
	case "data":
	case "audit":
		disk = 1
	default:
		return zero, errOpenBaoProviderStorage
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return zero, err
	}
	return openBaoStageRetirementInput{member: fields[1], archivedRun: fields[2], disk: disk}, nil
}
