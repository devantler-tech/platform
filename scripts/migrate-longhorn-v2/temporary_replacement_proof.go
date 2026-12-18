package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

// verify proves from one complete snapshot that the lost member is gone, the
// survivors are exactly the recorded members with ready V2 disks, and every
// missing copy is the lost member's. Survivors are only read.
func (r temporaryReplacement) verify(ctx context.Context, plan replacementPlan, replacementCopies bool) (inventory, error) {
	s, err := r.a.c.snapshot(ctx)
	if err != nil {
		return inventory{}, err
	}
	if err = r.proveLoss(ctx, plan, s); err != nil {
		return inventory{}, err
	}
	// The loss proof reads every record, terminating ones included; only the
	// strict checks that follow leave out the lost member's own deletions.
	s = withoutTerminatingLostRecords(s, r.lost)
	if s.reserve, err = observedTemporaryReserve(ctx, r.a.c, &s); err != nil {
		return inventory{}, err
	}
	if err = r.proveSurvivors(ctx, plan, s); err != nil {
		return inventory{}, err
	}
	replacement := ""
	if replacementCopies {
		replacement = r.replacement
	}
	if err = verifyExplainedDegradation(s, r.lost, plan.survivorNames(), replacement); err != nil {
		return inventory{}, err
	}
	return s, nil
}

// withoutTerminatingLostRecords leaves out the lost member's own Longhorn node
// and replicas once their deletion has begun, so a later dispatch can resume
// the cleanup wait. Any other terminating record is still refused.
func withoutTerminatingLostRecords(s inventory, lost string) inventory {
	removed := func(o object, name string) bool {
		return name == lost && value(o, "metadata", "deletionTimestamp") != nil
	}
	s.replicas = slices.DeleteFunc(slices.Clone(s.replicas), func(o object) bool { return removed(o, text(o, "spec", "nodeID")) })
	s.storageNodes = slices.DeleteFunc(slices.Clone(s.storageNodes), func(o object) bool { return removed(o, text(o, "metadata", "name")) })
	return s
}

// proveLoss requires the Kubernetes node to be gone under its name and its
// recorded identities, the provider to answer that the recorded server does
// not exist, and Longhorn to run nothing there.
func (r temporaryReplacement) proveLoss(ctx context.Context, plan replacementPlan, s inventory) error {
	lost := plan.lost
	refused := func(reason string) error { return errors.New("the lost member is not proven gone: " + reason) }
	node, err := r.a.c.get(ctx, "node", "", lost.Name, true)
	if err != nil || node != nil {
		return refused("its Kubernetes node is present or unreadable")
	}
	for _, n := range s.nodes {
		if text(n, "metadata", "name") == lost.Name || text(n, "metadata", "uid") == lost.NodeUID || text(n, "spec", "providerID") == lost.ProviderID ||
			strings.EqualFold(text(n, "status", "nodeInfo", "systemUUID"), lost.MachineUUID) {
			return refused("another Kubernetes node carries its identity")
		}
	}
	if err = readProviderServerAbsent(ctx, r.transport, r.token, lost.ProviderID); err != nil {
		return refused("the provider did not confirm that its server no longer exists")
	}
	for _, storage := range s.storageNodes {
		if text(storage, "metadata", "name") == lost.Name && (text(storage, "metadata", "uid") != lost.LonghornUID || ready(valueObject(storage, "status"))) {
			return refused("its Longhorn node is ready or was replaced")
		}
	}
	// Engines are never deleted, so any engine that still names the lost member,
	// even a stopped one, stops the operation before its first write.
	for _, e := range s.engines {
		if text(e, "spec", "nodeID") == lost.Name {
			return refused("a Longhorn engine still references it")
		}
	}
	for _, replica := range s.replicas {
		if text(replica, "spec", "nodeID") == lost.Name && text(replica, "status", "currentState") == "running" {
			return refused("a Longhorn replica still runs there")
		}
	}
	return nil
}

// proveSurvivors requires each surviving member to be exactly its recorded
// worker, partition and preparation, registered by this receipt with a ready
// and schedulable V2 disk, and its server running at the provider.
func (r temporaryReplacement) proveSurvivors(ctx context.Context, plan replacementPlan, s inventory) error {
	nodes, err := indexed(s.nodes)
	if err != nil {
		return err
	}
	storage, err := indexed(s.storageNodes)
	if err != nil {
		return err
	}
	uid := text(plan.activation, "metadata", "uid")
	servers := make([]object, 0, len(plan.survivors))
	for _, expected := range plan.survivors {
		refused := fmt.Errorf("surviving member %s does not match its recorded identity and ready V2 disk", expected.Name)
		n, lh := nodes[expected.Name], storage[expected.Name]
		registered, err := temporaryRecoveryRegistrationState(lh, uid, expected.Selection, s.reserve)
		if n == nil || lh == nil || err != nil || !registered || text(n, "metadata", "uid") != expected.NodeUID ||
			text(n, "spec", "providerID") != expected.ProviderID || !strings.EqualFold(text(n, "status", "nodeInfo", "systemUUID"), expected.MachineUUID) ||
			text(lh, "metadata", "uid") != expected.LonghornUID || !conditionsTrue(valueObject(lh, "status"), "Ready", "Schedulable") ||
			!conditionsTrue(valueObject(lh, "status", "diskStatus", "longhorn-v2"), "Ready", "Schedulable") {
			return refused
		}
		binding, err := r.a.readBinding(ctx, expected.Selection, n, lh, r.a.pools[strings.Split(expected.Selection, "-")[1]])
		if err == nil {
			binding, err = r.a.prepared(ctx, binding, expected)
		}
		if err != nil || !expected.SameStorageIdentity(binding) {
			return refused
		}
		servers = append(servers, n)
	}
	if len(servers) != 2 {
		return errTemporaryReplacement
	}
	if _, err = readElasticProviderServers(ctx, r.transport, r.token, servers); err != nil {
		return errors.New("the provider does not report both surviving servers running")
	}
	return nil
}

// verifyExplainedDegradation accepts exactly the loss of one member. Every V2
// volume keeps a healthy copy on each surviving member, is neither faulted nor
// served from the lost member, and any other replica is a stopped remnant on
// the lost member or, once registered, a rebuild on the replacement. V1
// volumes keep the normal three-copy rule.
func verifyExplainedDegradation(s inventory, lost string, survivors []string, replacement string) error {
	if lost == "" || len(survivors) != 2 || survivors[0] == survivors[1] || slices.Contains(survivors, lost) || replacement != "" && (replacement == lost || slices.Contains(survivors, replacement)) {
		return errTemporaryReplacement
	}
	if len(s.volumes) == 0 {
		return errors.New("complete volume inventory is required")
	}
	v1 := s
	v1.volumes = nil
	var v2 []object
	for _, v := range s.volumes {
		switch text(v, "spec", "dataEngine") {
		case "v1":
			v1.volumes = append(v1.volumes, v)
		case "v2":
			v2 = append(v2, v)
		default:
			return errors.New("volume engine is outside the migration contract")
		}
	}
	if len(v1.volumes) > 0 {
		if err := verifyRedundancy(v1); err != nil {
			return err
		}
	}
	nodes, err := indexed(s.nodes)
	if err != nil {
		return err
	}
	storage, err := indexed(s.storageNodes)
	if err != nil {
		return err
	}
	for _, objects := range [][]object{s.volumes, s.replicas, s.engines} {
		if _, err = indexed(objects); err != nil {
			return err
		}
	}
	for _, v := range v2 {
		name := text(v, "metadata", "name")
		state, health := text(v, "status", "state"), text(v, "status", "robustness")
		if value(v, "spec", "numberOfReplicas") != float64(3) {
			return errors.New("volume required redundancy is outside the migration contract")
		}
		settled := state == "attached" && (health == "healthy" || health == "degraded") ||
			state == "detached" && (health == "healthy" || health == "degraded" || health == "unknown")
		if !settled {
			refusal := "V2 volume " + name + " is faulted or not settled"
			if transitionalAttachmentState(state, health) {
				return unsettledStorageState(refusal)
			}
			return errors.New(refusal)
		}
		engine, modes, err := currentVolumeEngine(s, v, state, false)
		if err != nil {
			return err
		}
		if text(engine, "spec", "nodeID") == lost {
			return errors.New("V2 volume " + name + " is still served from the lost member")
		}
		copies := map[string]bool{}
		for _, replica := range s.replicas {
			if text(replica, "spec", "volumeName") != name {
				continue
			}
			node := text(replica, "spec", "nodeID")
			healthy := healthyCopy(replica, v, engine, state, false, modes, nodes, storage)
			switch {
			case healthy && (slices.Contains(survivors, node) || replacement != "" && node == replacement):
				copies[node] = true
			case node == lost && text(replica, "status", "currentState") != "running":
				// The lost member's remnant; its data went with the server.
			case replacement != "" && node == replacement:
				// A rebuild onto the registered replacement.
			case slices.Contains(survivors, node):
				return unsettledStorageState("V2 volume " + name + " has an unsettled replica on a surviving member")
			default:
				return errors.New("V2 volume " + name + " has a replica the lost member does not explain")
			}
		}
		if !copies[survivors[0]] || !copies[survivors[1]] {
			return unsettledStorageState("V2 volume " + name + " lacks a healthy copy on a surviving member")
		}
	}
	return nil
}

// verifyMembersHoldCopies requires every V2 volume to keep a healthy copy on each
// recorded member, so a third copy that Longhorn rebuilt on any other worker is
// never reported as the replacement's.
func verifyMembersHoldCopies(s inventory, members []string) error {
	nodes, err := indexed(s.nodes)
	if err != nil {
		return err
	}
	storage, err := indexed(s.storageNodes)
	if err != nil {
		return err
	}
	for _, v := range s.volumes {
		if text(v, "spec", "dataEngine") != "v2" {
			continue
		}
		name, state := text(v, "metadata", "name"), text(v, "status", "state")
		engine, modes, err := currentVolumeEngine(s, v, state, false)
		if err != nil {
			return err
		}
		held := map[string]bool{}
		for _, replica := range s.replicas {
			if text(replica, "spec", "volumeName") == name && healthyCopy(replica, v, engine, state, false, modes, nodes, storage) {
				held[text(replica, "spec", "nodeID")] = true
			}
		}
		for _, member := range members {
			if !held[member] {
				return errors.New("V2 volume " + name + " has no healthy copy on recorded member " + member)
			}
		}
	}
	return nil
}

// readProviderServerAbsent accepts only the provider's own not-found answer
// for the recorded server. Any other or uncertain reply refuses.
func readProviderServerAbsent(ctx context.Context, transport http.RoundTripper, token, providerID string) error {
	unproven := errors.New("the provider did not confirm the server is gone")
	id, err := strconv.ParseInt(strings.TrimPrefix(providerID, "hcloud://"), 10, 64)
	if token == "" || err != nil || id < 1 || id >= 1<<53 || !providerStatsHost.MatchString(providerID) {
		return unproven
	}
	if transport == nil {
		direct := &http.Transport{DisableCompression: true}
		defer direct.CloseIdleConnections()
		transport = direct
	}
	api := &http.Client{Transport: transport, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.hetzner.cloud/v1/servers/"+strconv.FormatInt(id, 10), nil)
	if err != nil {
		return unproven
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := api.Do(req)
	if err != nil {
		return unproven
	}
	raw, readErr := io.ReadAll(io.LimitReader(res.Body, benchmarkProviderReplyLimit+1))
	closeErr := res.Body.Close()
	if res.StatusCode != http.StatusNotFound || readErr != nil || closeErr != nil || len(raw) > benchmarkProviderReplyLimit ||
		strictjson.Validate(raw, map[string][]string{"": {"error"}, "error": {"code"}}) != nil {
		return unproven
	}
	var native struct{ Error struct{ Code string } }
	if json.Unmarshal(raw, &native) != nil || native.Error.Code != "not_found" {
		return unproven
	}
	return nil
}

// removeLostMember deletes only the lost member's own Longhorn records, each
// bound to its observed identity, after a fresh loss proof: its stopped
// replica remnants, its Longhorn node and the instance managers kept for it.
// Engines are never deleted; one that still references the lost member stops
// the operation. Each step is repeatable, so a later dispatch resumes it.
func (r temporaryReplacement) removeLostMember(ctx context.Context, plan replacementPlan, cm object, record temporaryActivationRecord) error {
	uid := text(cm, "metadata", "uid")
	registered, err := r.replacementRegistered(ctx, plan)
	if err != nil {
		return err
	}
	s, err := r.verify(ctx, plan, registered)
	if err != nil {
		return err
	}
	remove := func(plural string, o object, terminal ...string) error {
		if value(o, "metadata", "deletionTimestamp") != nil {
			return nil
		}
		if terminal != nil && !slices.Contains(terminal, text(o, "status", "currentState")) {
			return errors.New("a Longhorn " + plural + " record of the lost member has not stopped yet; the same confirmation resumes")
		}
		name := text(o, "metadata", "name")
		if !kubeName.MatchString(name) || text(o, "metadata", "namespace") != "longhorn-system" {
			return errTemporaryReplacement
		}
		if _, err := r.a.owned(ctx, uid, record); err != nil {
			return err
		}
		return r.a.c.deleteObserved(ctx, r.a.source, "/apis/longhorn.io/v1beta2/namespaces/longhorn-system/"+plural+"/"+name, o)
	}
	for _, replica := range s.replicas {
		if text(replica, "spec", "nodeID") != r.lost {
			continue
		}
		if err = remove("replicas", replica, "stopped", "error"); err != nil {
			return err
		}
	}
	storage, err := r.a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", r.lost, true)
	if err != nil {
		return err
	}
	if storage != nil {
		if text(storage, "metadata", "uid") != plan.lost.LonghornUID || ready(valueObject(storage, "status")) {
			return errTemporaryReplacement
		}
		if storage, err = r.unscheduleLostNode(ctx, plan, uid, record, storage); err != nil {
			return err
		}
		if err = remove("nodes", storage); err != nil {
			return err
		}
	}
	managers, err := r.a.c.list(ctx, "instancemanagers.longhorn.io", "longhorn-system")
	if err != nil {
		return err
	}
	for _, manager := range managers {
		if text(manager, "spec", "nodeID") != r.lost {
			continue
		}
		if err = remove("instancemanagers", manager, "error", "stopped", "unknown"); err != nil {
			return err
		}
	}
	err = waitReadyWithin(ctx, replacementCleanupLimit, func(ctx context.Context) error {
		for _, kind := range []string{"replicas.longhorn.io", "nodes.longhorn.io", "instancemanagers.longhorn.io"} {
			items, err := r.a.c.list(ctx, kind, "longhorn-system")
			if err != nil {
				return err
			}
			for _, item := range items {
				if text(item, "spec", "nodeID") == r.lost || kind == "nodes.longhorn.io" && text(item, "metadata", "name") == r.lost {
					return errors.New("the lost member's Longhorn records are still being removed")
				}
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("the lost member's Longhorn records were not removed in time; the same confirmation resumes: %w", err)
	}
	return nil
}

// unscheduleLostNode switches scheduling off on the lost member's Longhorn
// node before its record is removed: Longhorn refuses to delete a node record
// that still allows scheduling, even once its Kubernetes node is gone. The
// change is bound to the observed record. Afterwards the record must still be
// the lost member's, not ready and no longer schedulable.
func (r temporaryReplacement) unscheduleLostNode(ctx context.Context, plan replacementPlan, uid string, record temporaryActivationRecord, storage object) (object, error) {
	if value(storage, "metadata", "deletionTimestamp") != nil || value(storage, "spec", "allowScheduling") != true {
		return storage, nil
	}
	if _, err := r.a.owned(ctx, uid, record); err != nil {
		return nil, err
	}
	if err := r.a.c.patch(ctx, "nodes.longhorn.io", "longhorn-system", storage, object{"op": "replace", "path": "/spec/allowScheduling", "value": false}); err != nil {
		return nil, err
	}
	current, err := r.a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", r.lost, false)
	if err != nil {
		return nil, err
	}
	if text(current, "metadata", "uid") != plan.lost.LonghornUID || ready(valueObject(current, "status")) || value(current, "spec", "allowScheduling") == true {
		return nil, errTemporaryReplacement
	}
	return current, nil
}
