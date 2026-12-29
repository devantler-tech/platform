package main

import (
	"context"
	"errors"
	"slices"
	"time"
)

// CloudNativePG 1.31 joins a member in an init container of its Pod, without a separate
// join job. It gives a retained claim's name to a new member at once, and that member
// fills the original V1 claim again. These functions release the name from that Pod.

var errCNPGReusedMember = errors.New("the member that reused the original database name is unverified")

func cnpgReusedMember(original cnpgStandbyCutover, join benchmarkResource) bool {
	return join.Name != "" && join.Name == original.Consumer.Name
}

// joiningCNPGMember reports whether a Pod is a new member of this database that has the
// original name and claim. The operator does not list it as a member, because the claim
// has no owner, so it never gets a replication slot.
func joiningCNPGMember(pod, cluster object, original cnpgStandbyCutover) bool {
	identity := benchmarkIdentity(pod)
	if !recoveredNativeObject(pod, "v1", "Pod", original.Consumer.Namespace) || identity.Name != original.Consumer.Name ||
		!isolationUID.MatchString(identity.UID) || identity.UID == original.Consumer.UID || !cnpgOwned(pod, cluster) ||
		text(cluster, "status", "currentPrimary") == identity.Name || text(cluster, "status", "targetPrimary") == identity.Name ||
		text(pod, "metadata", "labels", "cnpg.io/instanceRole") == "primary" || !podReferencesClaim(pod, original.Claim.Name) {
		return false
	}
	containers, _ := value(pod, "spec", "initContainers").([]any)
	return slices.ContainsFunc(containers, func(raw any) bool {
		container, _ := raw.(object)
		command, _ := value(container, "command").([]any)
		return len(command) > 2 && command[0] == "/controller/manager" && command[1] == "instance" && command[2] == "join"
	})
}

// readCNPGNewMember waits until the operator has made the member that follows the evicted
// one. Before that, a detached original claim does not prove that its name stays unused.
func readCNPGNewMember(ctx context.Context, j *umamiStandbyReplacementJournal) (benchmarkResource, error) {
	original := j.record.Original
	cluster, err := j.c.get(ctx, "clusters.postgresql.cnpg.io", original.Database.Namespace, original.Database.Name, false)
	if err != nil || benchmarkIdentity(cluster) != original.Database {
		return benchmarkResource{}, errors.Join(err, errCNPGReusedMember)
	}
	pods, err := j.c.list(ctx, "pods", original.Consumer.Namespace)
	if err != nil {
		return benchmarkResource{}, err
	}
	for _, pod := range pods {
		identity := benchmarkIdentity(pod)
		if !cnpgOwned(pod, cluster) || identity == original.Consumer || j.record.OtherPods[identity.Name] == identity ||
			value(pod, "metadata", "deletionTimestamp") != nil {
			continue
		}
		if identity.Name == original.Consumer.Name && !joiningCNPGMember(pod, cluster, original) {
			return benchmarkResource{}, errCNPGReusedMember
		}
		return identity, nil
	}
	return benchmarkResource{}, errors.New("the operator has not made the new database member yet")
}

// readCNPGReusedMemberState returns the reusing Pod and the original claim. With
// present, that exact Pod must be the claim's only user. Without it, the Pod must be
// gone and the original volume detached.
func readCNPGReusedMemberState(ctx context.Context, j *umamiStandbyReplacementJournal, cluster object, pods []object,
	join benchmarkResource, present bool,
) (object, object, error) {
	c, original := j.c, j.record.Original
	for _, suffix := range []string{"-join", "-restore"} {
		if job, err := c.get(ctx, "jobs.batch", join.Namespace, original.Consumer.Name+suffix, true); err != nil || job != nil {
			return nil, nil, errors.Join(err, errCNPGReusedMember)
		}
	}
	var member object
	for _, pod := range pods {
		identity := benchmarkIdentity(pod)
		if j.record.OtherPods[identity.Name] == identity {
			continue
		}
		if present && identity == join && joiningCNPGMember(pod, cluster, original) {
			member = pod
			continue
		}
		if cnpgOwned(pod, cluster) || identity.Name == original.Consumer.Name || podReferencesClaim(pod, original.Claim.Name) {
			return nil, nil, errCNPGReusedMember
		}
	}
	if present && member == nil {
		return nil, nil, errCNPGReusedMember
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", original.Claim.Namespace, original.Claim.Name, false)
	if err != nil {
		return nil, nil, err
	}
	var pv, backend object
	if present {
		if pv, err = c.get(ctx, "persistentvolume", "", original.PV.Name, false); err == nil {
			backend, err = c.get(ctx, "volumes.longhorn.io", original.Volume.Namespace, original.Volume.Name, false)
		}
	} else {
		pv, backend, err = readDetachedUmamiBackend(ctx, c, original, "Bound")
	}
	if err != nil {
		return nil, nil, err
	}
	profile, admitted := cnpgStandbyTransition(cluster)
	if !admitted || original.Provider != nil || benchmarkIdentity(claim) != original.Claim ||
		benchmarkIdentity(pv) != original.PV || benchmarkIdentity(backend) != original.Volume ||
		!verifyOriginalV1ClaimBinding(profile, claim, pv, backend) || !umamiRetainedClaimMetadata(claim, original.Consumer.Name) {
		return nil, nil, errors.New("the original ownerless claim is not bound to the witnessed Retain volume")
	}
	_, err = j.read(ctx)
	return member, claim, err
}

// releaseCNPGReusedMember stops the Pod that reused the name. The name fence is in place,
// so the operator cannot make another one. The main database and the V2 standby stay.
func releaseCNPGReusedMember(ctx context.Context, j *umamiStandbyReplacementJournal) error {
	c, join := j.c, j.record.NameRelease.Join
	if err := waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		pod, err := c.get(ctx, "pod", join.Namespace, join.Name, true)
		if err != nil || pod == nil {
			return err
		}
		if benchmarkIdentity(pod) != join {
			return errors.Join(errReadinessTerminal, errCNPGReusedMember)
		}
		if value(pod, "metadata", "deletionTimestamp") != nil {
			return nil
		}
		observed, _, err := readUmamiNameReleaseState(ctx, j, join, true)
		if err != nil {
			return err
		}
		// A status update between the read and the delete is refused by the resource
		// version. The next pass reads and checks everything again.
		return c.deleteObservedWithPropagation(ctx, j.executor().Source,
			"/api/v1/namespaces/"+join.Namespace+"/pods/"+join.Name, observed, "Background")
	}); err != nil {
		return err
	}
	// PostgreSQL waits up to three minutes for its clients before it stops.
	return waitReadyWithin(ctx, 8*time.Minute, func(ctx context.Context) error {
		_, _, err := readUmamiNameReleaseState(ctx, j, join, false)
		return err
	})
}
