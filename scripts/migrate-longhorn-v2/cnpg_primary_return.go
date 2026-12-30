package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"
)

// A streaming recovery reads from a V2 standby. When a failover has already
// made the only V2 member the primary, that member has to become a standby
// first. This step hands the writer role to a V1 standby and changes no
// storage: every member keeps its Pod, claim and volume.
const returnCNPGPrimaryOperation = "return-cnpg-primary-to-v1"

var errCNPGPrimaryReturn = errors.New("the V2 primary and its V1 standbys do not match the reviewed starting point")

type cnpgPrimaryReturn struct {
	Writer  umamiV2Promotion
	Members map[string]cnpgPrimaryReturnMember
}

type cnpgPrimaryReturnMember struct {
	Pod, Claim, PV, Volume benchmarkResource
}

func runCNPGPrimaryReturn(ctx context.Context, c client, database cnpgSource, source, previous, target string) error {
	profile, admitted := cnpgStandbyProfileForSource(database)
	if c.context != "admin@prod" || !admitted || cnpgStreamingRecoveryDatabaseSource(database.Name) != database {
		return errCNPGPrimaryReturn
	}
	// A recovery or a V2 switchover on record means the move has begun. Going
	// back to V1 would then undo it.
	for _, name := range []string{"lh-cnpg-stream-" + database.Name, cnpgSwitchoverJournalName(database)} {
		journal, err := c.get(ctx, "configmap", umamiV2SwitchoverNamespace, name, true)
		if err != nil {
			return err
		}
		if journal != nil {
			return errCNPGPrimaryReturn
		}
	}
	before, err := observeCNPGMigration(ctx, c, database.Name, source)
	if err != nil {
		return err
	}
	witness, err := observeCNPGPrimaryReturn(ctx, c, before, previous, target)
	if err != nil {
		return err
	}
	latest, err := observeCNPGMigration(ctx, c, database.Name, source)
	if err != nil {
		return err
	}
	if err := validateCNPGObservation(before, latest); err != nil {
		return err
	}
	current, err := observeCNPGPrimaryReturn(ctx, c, latest, previous, target)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current.Members, witness.Members) || !umamiOriginalWriterCurrent(latest.Cluster, witness.Writer) {
		return errCNPGPrimaryReturn
	}
	if err := requestCNPGPrimaryReturn(ctx, c, database, source, target, current.Writer); err != nil {
		return err
	}
	return waitReadyWithin(ctx, 25*time.Minute, func(ctx context.Context) error {
		return verifyCNPGPrimaryReturned(ctx, c, database, source, target, profile.Instances, current)
	})
}

// observeCNPGPrimaryReturn accepts exactly one starting point: the primary is
// the only V2 member and every standby is a healthy original V1 member.
func observeCNPGPrimaryReturn(ctx context.Context, c client, observation cnpgObservation, previous, target string) (cnpgPrimaryReturn, error) {
	var none cnpgPrimaryReturn
	cluster := observation.Cluster
	profile, admitted := cnpgStandbyTransition(cluster)
	generation, ok := nativeObservationUint(value(cluster, "metadata", "generation"))
	since := text(cluster, "status", "targetPrimaryTimestamp")
	_, stampErr := time.Parse(time.RFC3339Nano, since)
	if !admitted || !ok || generation == 0 || stampErr != nil || previous == target ||
		len(observation.Pods) != profile.Instances || len(observation.States) != profile.Instances ||
		text(cluster, "status", "currentPrimary") != previous || text(cluster, "status", "targetPrimary") != previous ||
		cnpgRecoveryPodByName(observation.Pods, target) == nil {
		return none, errCNPGPrimaryReturn
	}
	members, err := readCNPGPrimaryReturnMembers(ctx, c, observation, previous)
	if err != nil {
		return none, err
	}
	return cnpgPrimaryReturn{Members: members, Writer: umamiV2Promotion{
		Database: benchmarkIdentity(cluster), Previous: members[previous].Pod, PreviousState: observation.States[previous],
		Generation: generation, PreviousTargetSince: since,
	}}, nil
}

func readCNPGPrimaryReturnMembers(ctx context.Context, c client, observation cnpgObservation, v2Member string) (map[string]cnpgPrimaryReturnMember, error) {
	cluster := observation.Cluster
	profile, admitted := cnpgStandbyTransition(cluster)
	if !admitted {
		return nil, errCNPGPrimaryReturn
	}
	members := make(map[string]cnpgPrimaryReturnMember, len(observation.Pods))
	for _, pod := range observation.Pods {
		name := text(pod, "metadata", "name")
		member := cnpgPrimaryReturnMember{Pod: benchmarkIdentity(pod)}
		if name == v2Member {
			binding := cnpgStreamSource{Cluster: benchmarkIdentity(cluster), Member: member.Pod, Capacity: profile.Size}
			if err := c.bindCNPGStreamStorage(ctx, pod, &binding); err != nil {
				return nil, err
			}
			volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", binding.Volume.Name, false)
			if err != nil || benchmarkIdentity(volume) != binding.Volume || text(volume, "spec", "dataEngine") != "v2" {
				return nil, errors.Join(err, errCNPGPrimaryReturn)
			}
			member.Claim, member.PV, member.Volume = binding.Claim, binding.PV, binding.Volume
		} else {
			storage, err := readCNPGPromotionStorage(ctx, c, cluster, pod, name)
			if err != nil {
				return nil, err
			}
			member.Claim, member.PV, member.Volume = storage.Claim, storage.PV, storage.Volume
		}
		members[name] = member
	}
	return members, nil
}

func requestCNPGPrimaryReturn(ctx context.Context, c client, database cnpgSource, source, target string, writer umamiV2Promotion) error {
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	cluster, err := c.get(ctx, "clusters.postgresql.cnpg.io", database.Namespace, database.Name, false)
	if err != nil {
		return err
	}
	if !umamiOriginalWriterCurrent(cluster, writer) {
		return errCNPGPrimaryReturn
	}
	updates, err := cnpgV2SwitchoverPatch(database, cluster, writer.Previous.Name, target, time.Now())
	if err != nil {
		return err
	}
	body, err := json.Marshal(updates)
	if err != nil {
		return err
	}
	output, err := c.kubectl(ctx, nil, "-n", database.Namespace, "patch", "clusters.postgresql.cnpg.io", database.Name,
		"--subresource=status", "--type=json", "--patch="+string(body), "-o", "json")
	var confirmation object
	if err != nil || json.Unmarshal(output, &confirmation) != nil || benchmarkIdentity(confirmation) != benchmarkIdentity(cluster) ||
		text(confirmation, "status", "targetPrimary") != target {
		return errors.New("the switchover acknowledgement is unverified, read the database state before any other step")
	}
	return nil
}

func verifyCNPGPrimaryReturned(ctx context.Context, c client, database cnpgSource, source, target string, instances int, witness cnpgPrimaryReturn) error {
	current, err := observeCNPGMigration(ctx, c, database.Name, source)
	if err != nil {
		return err
	}
	if benchmarkIdentity(current.Cluster) != witness.Writer.Database {
		return errors.Join(errReadinessTerminal, errors.New("the witnessed database cluster was replaced"))
	}
	if err := verifyUmamiPromotionHistory(witness.Writer.PreviousState, current, target, instances); err != nil {
		return err
	}
	members, err := readCNPGPrimaryReturnMembers(ctx, c, current, witness.Writer.Previous.Name)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(members, witness.Members) {
		return errors.New("a database member or its storage changed during the switchover")
	}
	writer := cnpgRecoveryPodByName(current.Pods, target)
	if err := verifyUmamiTimeline(ctx, c, current.Cluster, writer, witness.Writer.PreviousState, current.States[target]); err != nil {
		return err
	}
	return verifyUmamiWriterService(ctx, c, current.Cluster, writer)
}
