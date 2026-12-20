package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/devantler-tech/platform/internal/longhornmigration"
)

// replaceLostTemporaryMemberOperation replaces one recorded temporary V2 member
// whose server the provider has deleted with the pool's new member.
const replaceLostTemporaryMemberOperation = "replace-lost-temporary-v2-member"

// replacementConfirmation names the lost member and the replacement node. Only
// the two V1-slot members can be replaced; the retained V2 slot cannot.
var replacementConfirmation = regexp.MustCompile(`^replace-lost-longhorn-v2-member:(autoscale-longhorn-v1-` + longhornmigration.NodeSuffix +
	`):(autoscale-longhorn-v1-` + longhornmigration.NodeSuffix + `)$`)

// replacementRebuildLimit bounds the wait for every volume to regain three
// healthy copies; the workflow deadline can end it sooner.
var replacementRebuildLimit = 60 * time.Minute

// replacementRebuildPoll spaces the complete storage reads of that wait.
var replacementRebuildPoll = 30 * time.Second

// replacementCleanupLimit bounds each wait for the lost member's records to go.
var replacementCleanupLimit = 10 * time.Minute

var errTemporaryReplacement = errors.New("the lost temporary V2 member replacement is unproven")

// authorizeTemporaryReplacement binds one first-attempt main dispatch to the
// exact lost member and replacement node named in its confirmation.
func authorizeTemporaryReplacement(getenv func(string) string) (lost, replacement string, err error) {
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	match := replacementConfirmation.FindStringSubmatch(confirmation)
	if getenv("LONGHORN_V2_OPERATION") != replaceLostTemporaryMemberOperation || getenv("LONGHORN_V2_NODE") != "" ||
		getenv("LONGHORN_V2_DATABASE") != "" || match == nil || match[1] == match[2] {
		return "", "", errors.New("the exact lost member and replacement node confirmation is required")
	}
	if err = authorizeWorkflow(getenv, confirmation); err != nil {
		return "", "", err
	}
	return match[1], match[2], nil
}

type temporaryReplacement struct {
	a                 temporaryV2Activation
	lost, replacement string
	token             string
	transport         http.RoundTripper
	// rebind reads the recorded replacement again; nil uses replacementBinding.
	rebind func(context.Context, replacementPlan, temporaryV2Binding) (temporaryV2Binding, error)
}

// replacementPlan is the intent read from the activation receipt: the lost
// member's binding and selection, and the two surviving members.
type replacementPlan struct {
	activation object
	record     temporaryActivationRecord
	selection  string
	lost       temporaryV2Binding
	survivors  []temporaryV2Binding
	journal    string
	// recorded reports that the receipt already names the replacement.
	recorded bool
}

func (plan replacementPlan) survivorNames() []string {
	names := make([]string, 0, len(plan.survivors))
	for _, b := range plan.survivors {
		names = append(names, b.Name)
	}
	return names
}

// assignment maps every selection to its member after the replacement.
func (plan replacementPlan) assignment(replacement string) map[string]string {
	assignment := map[string]string{plan.selection: replacement}
	for _, b := range plan.survivors {
		assignment[b.Selection] = b.Name
	}
	return assignment
}

// plan reads the completed activation receipt. The lost node must be a current
// member, or the member the receipt's latest replacement already replaced with
// exactly this replacement; nothing else is accepted.
func (r temporaryReplacement) plan(ctx context.Context) (replacementPlan, error) {
	cm, record, err := r.a.read(ctx)
	if err != nil || cm == nil || r.lost == r.replacement {
		return replacementPlan{}, errTemporaryReplacement
	}
	plan := replacementPlan{activation: cm, record: record}
	for _, selection := range []string{"temporary-v1-1", "temporary-v1-2"} {
		current := record.Targets[selection]
		if current.Name == r.lost && record.Completed {
			plan.selection, plan.lost = selection, current
		}
		if n := len(record.Replaced); n > 0 && current.Name == r.replacement {
			last := record.Replaced[n-1]
			if last.Lost.Selection == selection && last.Lost.Name == r.lost && last.Replacement == r.replacement {
				plan.selection, plan.lost, plan.recorded = selection, last.Lost, true
			}
		}
	}
	if plan.selection == "" {
		return replacementPlan{}, errors.New("the activation receipt does not record the lost node as a replaceable member")
	}
	for _, history := range record.Replaced {
		if history.Lost.Name == r.replacement {
			return replacementPlan{}, errTemporaryReplacement
		}
	}
	for _, selection := range temporaryV2Selections {
		b := record.Targets[selection]
		if selection == plan.selection {
			continue
		}
		if b.Name == r.replacement || b.Name == r.lost {
			return replacementPlan{}, errTemporaryReplacement
		}
		plan.survivors = append(plan.survivors, b)
	}
	plan.journal = longhornmigration.PreparationJournal(plan.selection, r.replacement, true)
	return plan, nil
}

// run proves the loss and the survivors on every dispatch before anything else.
// The first dispatch prepares the replacement under its own receipt and ends,
// so the raw disk is only enabled after that preparation run concluded
// successfully. A later dispatch records the replacement, removes the lost
// member's Longhorn records, registers the new disk and waits for redundancy.
func (r temporaryReplacement) run(ctx context.Context) error {
	if r.token == "" || r.a.c.context != "admin@prod" {
		return errTemporaryReplacement
	}
	if err := sourceCurrent(ctx, r.a.c.run, r.a.source); err != nil {
		return err
	}
	plan, err := r.plan(ctx)
	if err != nil {
		return err
	}
	registered, err := r.replacementRegistered(ctx, plan)
	if err != nil {
		return err
	}
	if registered && !plan.recorded {
		return errors.New("the replacement's raw disk is registered but the activation receipt does not record it")
	}
	if _, err = r.verify(ctx, plan, registered); err != nil {
		return err
	}
	p := r.preparation(plan)
	if !plan.recorded {
		prepared, err := r.preparedByConcludedRun(ctx, p)
		if err != nil {
			return err
		}
		if !prepared {
			if err = p.prepare(ctx); err != nil {
				return fmt.Errorf("replacement preparation held: %w", err)
			}
			fmt.Println("LONGHORN_V2_MEMBER_REPLACEMENT=PREPARED selection=" + plan.selection + " writes=replacement-only")
			fmt.Println("Dispatch the same confirmation again after this run succeeds to record, register and rebuild.")
			return nil
		}
	}
	cm, record, err := r.claim(ctx, plan)
	if err != nil {
		return err
	}
	if err = r.removeLostMember(ctx, plan, cm, record); err != nil {
		return err
	}
	if err = r.register(ctx, plan, cm, record); err != nil {
		return err
	}
	if err = r.awaitRedundancy(ctx, plan, cm, record); err != nil {
		return err
	}
	fmt.Println("LONGHORN_V2_MEMBER_REPLACEMENT=VERIFIED selection=" + plan.selection + " replicas=3 lostRecordsRemoved=true")
	return nil
}

func (r temporaryReplacement) preparation(plan replacementPlan) temporaryPreparation {
	c := r.a.c
	c.inventoryPools = r.a.pools
	c.inventoryAssignment = plan.assignment(r.replacement)
	survivors := plan.survivorNames()
	return temporaryPreparation{
		preparation: preparation{c: c, target: r.replacement, name: plan.journal, temporarySelection: plan.selection,
			source: r.a.source, owner: r.a.owner, pools: r.a.pools, supersedes: plan.lost.PreparationUID},
		reader: r.a.reader, staging: true, preStaged: true, budget: verifyReplacementBudget,
		redundancy: func(s inventory) error { return verifyExplainedDegradation(s, r.lost, survivors, "") },
	}
}

// preparedByConcludedRun reports whether the replacement's receipt is prepared
// by an earlier run that concluded successfully. Any other existing receipt
// returns false so the preparation can resume or recheck it.
func (r temporaryReplacement) preparedByConcludedRun(ctx context.Context, p temporaryPreparation) (bool, error) {
	cm, j, err := p.readRecord(ctx)
	if err != nil {
		return false, err
	}
	if cm == nil || j.Phase != "prepared" || j.OwnerRun == r.a.owner {
		return false, nil
	}
	run, err := previousMigrationRun(ctx, r.a.c, j.OwnerRun, j.Source)
	return err == nil && text(run, "conclusion") == "success", nil
}

// replacementRegistered reads the replacement's Longhorn node. Only the empty
// fence or this receipt's own registration is accepted.
func (r temporaryReplacement) replacementRegistered(ctx context.Context, plan replacementPlan) (bool, error) {
	storage, err := r.a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", r.replacement, false)
	if err != nil {
		return false, errTemporaryReplacement
	}
	return temporaryRegistrationState(storage, text(plan.activation, "metadata", "uid"), plan.selection)
}

// claim records the replacement in the activation receipt before any lost
// member's record is removed, or adopts that record after its earlier run
// ended. The roster stays complete: readers still require each recorded disk's
// own registration and check redundancy themselves, so they refuse the
// replacement until its disk is registered.
func (r temporaryReplacement) claim(ctx context.Context, plan replacementPlan) (object, temporaryActivationRecord, error) {
	record := plan.record
	if plan.recorded {
		// The recorded replacement must still be the same disk before any lost
		// member's record is removed.
		rebind := r.rebind
		if rebind == nil {
			rebind = r.replacementBinding
		}
		if _, err := rebind(ctx, plan, record.Targets[plan.selection]); err != nil {
			return nil, temporaryActivationRecord{}, err
		}
		if record.OwnerRun == r.a.owner && record.Source == r.a.source {
			return plan.activation, record, nil
		}
		if err := previousRunCompleted(ctx, r.a.c, record.OwnerRun, record.Source); err != nil {
			return nil, temporaryActivationRecord{}, err
		}
		record.OwnerRun, record.Source = r.a.owner, r.a.source
		cm, err := r.a.persist(ctx, plan.activation, record)
		return cm, record, err
	}
	binding, err := r.replacementBinding(ctx, plan, temporaryV2Binding{Preparation: plan.journal})
	if err != nil {
		return nil, temporaryActivationRecord{}, err
	}
	next := record
	next.Targets = maps.Clone(record.Targets)
	next.Targets[plan.selection] = binding
	next.Replaced = append(slices.Clone(record.Replaced), temporaryActivationReplacement{Lost: plan.lost, Replacement: r.replacement, Source: record.Source, OwnerRun: record.OwnerRun})
	next.Version, next.Source, next.OwnerRun = 2, r.a.source, r.a.owner
	if err = sourceCurrent(ctx, r.a.c.run, r.a.source); err != nil {
		return nil, temporaryActivationRecord{}, err
	}
	cm, err := r.a.persist(ctx, plan.activation, next)
	return cm, next, err
}

// replacementBinding reads the replacement's native identities and binds them
// to its completed receipt, which must supersede the lost member's receipt.
func (r temporaryReplacement) replacementBinding(ctx context.Context, plan replacementPlan, expected temporaryV2Binding) (temporaryV2Binding, error) {
	node, err := r.a.c.get(ctx, "node", "", r.replacement, false)
	if err != nil {
		return temporaryV2Binding{}, errTemporaryReplacement
	}
	storage, err := r.a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", r.replacement, false)
	if err != nil {
		return temporaryV2Binding{}, errTemporaryReplacement
	}
	binding, err := r.a.readBinding(ctx, plan.selection, node, storage, r.a.pools["v1"])
	if err != nil {
		return temporaryV2Binding{}, err
	}
	binding, err = r.a.prepared(ctx, binding, expected)
	if err != nil {
		return temporaryV2Binding{}, err
	}
	receipt, err := r.a.c.get(ctx, "configmap", "longhorn-system", plan.journal, false)
	if err != nil {
		return temporaryV2Binding{}, errTemporaryReplacement
	}
	record, err := preparedTemporaryBinding(receipt, binding)
	if err != nil || record.Supersedes != plan.lost.PreparationUID || text(receipt, "metadata", "uid") != binding.PreparationUID {
		return temporaryV2Binding{}, errors.New("the replacement's receipt does not supersede the lost member's receipt")
	}
	if expected.PreparationUID != "" && !expected.SameStorageIdentity(binding) {
		return temporaryV2Binding{}, errTemporaryReplacement
	}
	return binding, nil
}

// register enables the replacement's raw disk with the same single patch the
// original registration used, owned by the activation receipt, then waits for
// Longhorn to report the disk ready and schedulable.
func (r temporaryReplacement) register(ctx context.Context, plan replacementPlan, cm object, record temporaryActivationRecord) error {
	uid := text(cm, "metadata", "uid")
	registered, err := r.replacementRegistered(ctx, plan)
	if err != nil {
		return err
	}
	if !registered {
		if _, err = r.environment(ctx, plan); err != nil {
			return err
		}
	}
	if _, err = r.replacementBinding(ctx, plan, record.Targets[plan.selection]); err != nil {
		return err
	}
	storage, err := r.a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", r.replacement, false)
	if err != nil || text(storage, "metadata", "uid") != record.Targets[plan.selection].LonghornUID {
		return errTemporaryReplacement
	}
	if registered, err = temporaryRegistrationState(storage, uid, plan.selection); err != nil {
		return err
	}
	if !registered {
		if _, err = r.a.owned(ctx, uid, record); err != nil {
			return err
		}
		if err = r.a.c.patch(ctx, "nodes.longhorn.io", "longhorn-system", storage, registrationChanges(storage, uid, plan.selection)...); err != nil {
			return err
		}
	}
	return waitReady(ctx, func(ctx context.Context) error {
		current, err := r.a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", r.replacement, false)
		if err != nil {
			return err
		}
		registered, err := temporaryRegistrationState(current, uid, plan.selection)
		if err != nil || !registered {
			return errors.Join(errReadinessTerminal, errors.New("the replacement's registration changed"))
		}
		if !conditionsTrue(valueObject(current, "status"), "Ready", "Schedulable") ||
			!conditionsTrue(valueObject(current, "status", "diskStatus", "longhorn-v2"), "Ready", "Schedulable") {
			return errors.New("the replacement's raw disk is not ready and schedulable yet")
		}
		return nil
	})
}

// environment repeats the registration environment with the lost member's
// exactly explained degradation in place of the three-copy rule.
func (r temporaryReplacement) environment(ctx context.Context, plan replacementPlan) (inventory, error) {
	if err := verifyBudgetSettings(ctx, r.a.c); err != nil {
		return inventory{}, err
	}
	if err := verifyV2Settings(ctx, r.a.c); err != nil {
		return inventory{}, err
	}
	s, err := r.verify(ctx, plan, false)
	if err != nil {
		return inventory{}, err
	}
	if err = verifyMigrationCapacity(s.nodes, r.a.pools); err != nil {
		return inventory{}, err
	}
	if err = verifyReplacementBudget(s); err != nil {
		return inventory{}, err
	}
	managers, err := r.a.c.list(ctx, "instancemanagers.longhorn.io", "longhorn-system")
	if err != nil || verifyV2Clients(s, managers, r.a.pools, v2ManagerImage) != nil {
		return inventory{}, errors.New("V2 instance managers do not match the current worker roster")
	}
	for _, node := range s.nodes {
		if !inventoryTarget.MatchString(text(node, "metadata", "name")) && text(node, "metadata", "labels", migrationPoolLabel) == "" {
			continue
		}
		if value(node, "spec", "unschedulable") == true || text(node, "metadata", "annotations", fenceAnnotation) != "" || text(node, "status", "allocatable", "cpu") != "8" {
			return inventory{}, errTemporaryReplacement
		}
	}
	for _, replica := range s.replicas {
		if text(replica, "spec", "nodeID") == r.replacement {
			return inventory{}, errors.New("a replica is already scheduled on the unregistered replacement")
		}
	}
	if _, err = (hostMemoryReboot{c: r.a.c}).databases(ctx, nil); err != nil {
		return inventory{}, fmt.Errorf("member replacement held [stage=database-health]: %w", err)
	}
	if err = requireBenchmarkBaseline(ctx, r.a.c, s.nodes); err != nil {
		return inventory{}, err
	}
	return s, nil
}

// awaitRedundancy waits, bounded, until every volume has three healthy copies
// again. A timeout deletes nothing; the same confirmation resumes the wait.
func (r temporaryReplacement) awaitRedundancy(ctx context.Context, plan replacementPlan, cm object, record temporaryActivationRecord) error {
	uid := text(cm, "metadata", "uid")
	err := waitReadyEvery(ctx, replacementRebuildLimit, replacementRebuildPoll, func(ctx context.Context) error {
		if _, err := r.a.owned(ctx, uid, record); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		registered, err := r.replacementRegistered(ctx, plan)
		if err != nil || !registered {
			return errors.Join(errReadinessTerminal, errors.New("the replacement's registration changed"))
		}
		s, err := r.a.c.snapshot(ctx)
		if err != nil {
			return err
		}
		if err = verifyRedundancy(s); err != nil {
			return err
		}
		return verifyMembersHoldCopies(s, append(plan.survivorNames(), r.replacement))
	})
	if err != nil {
		return fmt.Errorf("the replacement is registered and recorded, but not every volume has three healthy copies yet; "+
			"nothing was deleted, and the same confirmation resumes the wait: %w", err)
	}
	s, err := v2Environment(ctx, r.a.c, r.a.pools)
	if err != nil {
		return err
	}
	if err = verifyMembersHoldCopies(s, append(plan.survivorNames(), r.replacement)); err != nil {
		return err
	}
	for _, binding := range record.Targets {
		name, _, err := resolveTemporaryAssignedTarget(binding.Selection, s.nodes, r.a.pools, recordedAssignment(record.Targets))
		if err != nil || name != binding.Name {
			return errTemporaryReplacement
		}
	}
	_, err = r.a.owned(ctx, uid, record)
	return err
}
