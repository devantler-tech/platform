package main

import (
	"context"
	"errors"
	"strings"
)

const (
	observeCNPGV1StandbyOperation = "observe-cnpg-v1-standby"
	replaceCNPGV1StandbyOperation = "replace-cnpg-v1-standby"
	resumeCNPGV1StandbyOperation  = "resume-cnpg-v1-standby"
	recoverCNPGV1StandbyOperation = "recover-cnpg-v1-standby-name"
	switchCNPGPrimaryOperation    = "switch-cnpg-primary-to-v2"
)

type cnpgStreamingCutoverGrant struct {
	Database        cnpgSource
	Original, Spare string
	Resume          umamiStandbyResume
	Recovery        umamiStandbyNameRecovery
}

func authorizeCNPGStreamingCutover(getenv func(string) string, operation string) (grant cnpgStreamingCutoverGrant, err error) {
	grant.Database = cnpgStreamingRecoveryDatabaseSource(getenv("LONGHORN_V2_DATABASE"))
	if grant.Database.Name == "" {
		return cnpgStreamingCutoverGrant{}, errCNPGStreamingCutoverProof
	}
	database := grant.Database.Name
	switch operation {
	case observeCNPGV1StandbyOperation, replaceCNPGV1StandbyOperation, switchCNPGPrimaryOperation, returnCNPGPrimaryOperation:
		grant.Original, grant.Spare, err = authorizeCNPGStandbyTarget(getenv, operation, database)
	case resumeCNPGV1StandbyOperation:
		grant.Resume, err = authorizeCNPGStandbyResume(getenv, operation, database)
	case recoverCNPGV1StandbyOperation:
		grant.Recovery, err = authorizeCNPGStandbyNameRecovery(getenv, operation, database)
	default:
		err = errCNPGStreamingCutoverProof
	}
	if err != nil {
		return cnpgStreamingCutoverGrant{}, err
	}
	return grant, nil
}

func runCNPGStreamingCutover(ctx context.Context, c client, getenv func(string) string, operation string) error {
	grant, err := authorizeCNPGStreamingCutover(getenv, operation)
	if err != nil {
		return err
	}
	// These steps can have to release a reused claim name, which proves every API server's
	// address at the provider. Refuse before the first change, not in the middle.
	switch operation {
	case replaceCNPGV1StandbyOperation, resumeCNPGV1StandbyOperation, recoverCNPGV1StandbyOperation:
		if strings.TrimSpace(getenv("HCLOUD_TOKEN")) == "" {
			return errors.New("the database member replacement needs the provider credential before its first change")
		}
	}
	owner := umamiReplacementOwner{Source: getenv("GITHUB_SHA"), Run: getenv("GITHUB_RUN_ID")}
	c.cnpgStreamingCutover = grant.Database
	switch operation {
	case observeCNPGV1StandbyOperation:
		witness, err := observeCNPGStandbyCutover(ctx, c, owner.Source, grant.Database, grant.Original, grant.Spare)
		if err != nil {
			return err
		}
		return verifyCNPGStandbyEvictionAdmission(ctx, c, owner.Source, grant.Database, witness)
	case replaceCNPGV1StandbyOperation:
		return runCNPGStandbyReplacement(ctx, c, owner.Source, owner.Run, grant.Database, grant.Original, grant.Spare)
	case resumeCNPGV1StandbyOperation:
		return resumeCNPGStandbyReplacement(ctx, c, owner, grant.Resume, grant.Database.Name)
	case recoverCNPGV1StandbyOperation:
		return runUmamiNameRecovery(ctx, c, grant.Recovery, owner)
	case switchCNPGPrimaryOperation:
		return runCNPGV2Switchover(ctx, c, grant.Database, owner.Source, owner.Run, grant.Original, grant.Spare)
	case returnCNPGPrimaryOperation:
		return runCNPGPrimaryReturn(ctx, c, grant.Database, owner.Source, grant.Original, grant.Spare)
	}
	return errors.New("the PostgreSQL V1 cutover operation is not recognized")
}
