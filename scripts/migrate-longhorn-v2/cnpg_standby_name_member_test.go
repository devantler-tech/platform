package main

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

const reusedMemberUID = "cfcdedd7-4aab-4925-aa68-afd102c2568f"

type reusedMemberState struct {
	cluster, claim, pv, volume, job object
	pods                            []object
	journal                         umamiStandbyReplacementJournal
	join                            benchmarkResource
}

func (s *reusedMemberState) member() object {
	return cnpgRecoveryPodByName(s.pods, s.join.Name)
}

// reusedMemberFixture is the state after the eviction: the operator made a new Pod with
// the old name, which joins on the retained claim.
func reusedMemberFixture(t *testing.T) *reusedMemberState {
	t.Helper()
	observation, pod, claim, pv, volume, pdb := umamiStandbyCutoverFixture(t)
	name := text(pod, "metadata", "name")
	witness, err := bindUmamiStandbyCutover(observation, observation.Pods, name, claim, pv, volume, pdb)
	if err != nil {
		t.Fatal(err)
	}
	meta := valueObject(claim, "metadata")
	delete(meta, "ownerReferences")
	meta["annotations"] = object{"cnpg.io/pvcStatus": "detached"}
	valueObject(meta, "labels")["cnpg.io/instanceName"] = name
	state := &reusedMemberState{cluster: observation.Cluster, claim: claim, pv: pv, volume: volume, pods: observation.Pods,
		join: benchmarkResource{Name: name, Namespace: "umami", UID: reusedMemberUID}}
	pod["apiVersion"], pod["kind"] = "v1", "Pod"
	valueObject(pod, "metadata")["uid"] = reusedMemberUID
	valueObject(pod, "spec")["initContainers"] = []any{object{"name": "bootstrap-instance",
		"command": []any{"/controller/manager", "instance", "join", "--parent-node", "umami-db-rw"}}}
	conditions, _ := value(observation.Cluster, "status", "conditions").([]any)
	valueObject(observation.Cluster, "status")["conditions"] = append(conditions, object{"type": "ContinuousArchiving", "status": "True"})
	record := umamiStandbyReplacementRecord{Version: 1, Run: "100", Source: "1111111111111111111111111111111111111111",
		Phase: umamiReplacementEvictionPending, Original: witness, OtherPods: map[string]benchmarkResource{}}
	for _, other := range observation.Pods {
		if identity := benchmarkIdentity(other); identity.Name != name {
			record.OtherPods[identity.Name] = identity
		}
	}
	record.Primary = record.OtherPods[text(observation.Cluster, "status", "currentPrimary")]
	valueObject(cnpgRecoveryPodByName(state.pods, record.Primary.Name), "metadata", "labels")["cnpg.io/instanceRole"] = "primary"
	state.journal = umamiStandbyReplacementJournal{uid: freshTestUID, record: record}
	state.journal.c = client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if data != nil || program != "kubectl" || len(args) < 5 || args[2] != "get" {
			t.Fatalf("the check wrote something: %q %q", program, args)
		}
		if args[4] == "--output=json" {
			items := map[string][]object{"pods": state.pods}[args[3]]
			return json.Marshal(object{"apiVersion": "v1", "kind": "List", "items": append([]object{}, items...)})
		}
		encoded, err := json.Marshal(state.journal.record)
		if err != nil {
			return nil, err
		}
		found := map[string]object{"clusters.postgresql.cnpg.io": state.cluster, "persistentvolumeclaim": state.claim,
			"persistentvolume": state.pv, "volumes.longhorn.io": state.volume, "jobs.batch": state.job,
			"pod": cnpgRecoveryPodByName(state.pods, args[4]),
			"volumeattachments.longhorn.io": {"apiVersion": "longhorn.io/v1beta2", "kind": "VolumeAttachment",
				"metadata": object{"name": args[4], "namespace": "longhorn-system", "uid": freshTestUID, "resourceVersion": "5",
					"ownerReferences": []any{object{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "name": args[4],
						"uid": text(state.volume, "metadata", "uid"), "controller": true}}},
				"spec": object{"volume": args[4]}},
			"configmap": {"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": object{"name": args[4], "namespace": umamiStandbyJournalNamespace, "uid": freshTestUID, "resourceVersion": "4",
					"labels": object{"app.kubernetes.io/managed-by": "github-actions", "storage.platform.devantler.tech/recovery-run": "100"}},
				"data": object{"record": string(encoded)}},
		}[args[3]]
		if found == nil {
			return nil, nil
		}
		return json.Marshal(found)
	}}
	return state
}

func TestReusedDatabaseNameIsReleasedOnlyFromTheNewMember(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*reusedMemberState)
		want bool
	}{
		{name: "joined on the retained claim", want: true, edit: func(*reusedMemberState) {}},
		{name: "still joining", want: true, edit: func(s *reusedMemberState) {
			valueObject(s.member(), "status")["phase"] = "Pending"
			valueObject(s.volume, "status")["state"] = "attaching"
		}},
		{name: "the evicted member itself", edit: func(s *reusedMemberState) {
			valueObject(s.member(), "metadata")["uid"] = s.journal.record.Original.Consumer.UID
		}},
		{name: "replaced once more", edit: func(s *reusedMemberState) { valueObject(s.member(), "metadata")["uid"] = freshTestUID }},
		{name: "not a joining member", edit: func(s *reusedMemberState) { delete(valueObject(s.member(), "spec"), "initContainers") }},
		{name: "foreign Pod", edit: func(s *reusedMemberState) { delete(valueObject(s.member(), "metadata"), "ownerReferences") }},
		{name: "serves writes", edit: func(s *reusedMemberState) {
			valueObject(s.member(), "metadata", "labels")["cnpg.io/instanceRole"] = "primary"
		}},
		{name: "on another claim", edit: func(s *reusedMemberState) {
			valueObject(s.member(), "spec")["volumes"] = []any{object{"persistentVolumeClaim": object{"claimName": "other"}}}
		}},
		{name: "a second Pod uses the claim", edit: func(s *reusedMemberState) {
			s.pods = append(s.pods, object{"metadata": object{"name": "other", "namespace": "umami", "uid": freshTestUID},
				"spec": object{"volumes": []any{object{"persistentVolumeClaim": object{"claimName": s.join.Name}}}}})
		}},
		{name: "a job of the old kind exists", edit: func(s *reusedMemberState) {
			s.job = object{"metadata": object{"name": s.join.Name + "-join", "uid": freshTestUID, "resourceVersion": "3"}}
		}},
		{name: "the operator owns the claim again", edit: func(s *reusedMemberState) {
			valueObject(s.claim, "metadata", "annotations")["cnpg.io/pvcStatus"] = "ready"
		}},
		{name: "the volume would go with its claim", edit: func(s *reusedMemberState) {
			valueObject(s.pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
		}},
		{name: "the main member changed", edit: func(s *reusedMemberState) { valueObject(s.cluster, "status")["targetPrimary"] = s.join.Name }},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := reusedMemberFixture(t)
			test.edit(state)
			pod, claim, err := readUmamiNameReleaseState(t.Context(), &state.journal, state.join, true)
			if (err == nil) != test.want {
				t.Fatalf("state check returned %v, want accepted %t", err, test.want)
			}
			if test.want && (benchmarkIdentity(pod) != state.join || benchmarkIdentity(claim) != state.journal.record.Original.Claim) {
				t.Fatalf("the check returned %v and %v", benchmarkIdentity(pod), benchmarkIdentity(claim))
			}
		})
	}
}

func TestReusedDatabaseClaimIsReleasedOnlyAfterItsMemberIsGone(t *testing.T) {
	state := reusedMemberFixture(t)
	check := func() error {
		_, _, err := readUmamiNameReleaseState(t.Context(), &state.journal, state.join, false)
		return err
	}
	detached := object{"state": "detached", "robustness": "unknown", "currentNodeID": "",
		"kubernetesStatus": value(state.volume, "status", "kubernetesStatus")}
	attached := state.volume["status"]
	state.volume["status"] = detached
	if check() == nil {
		t.Fatal("the claim was released while its member still existed")
	}
	state.pods = slices.DeleteFunc(state.pods, func(pod object) bool { return text(pod, "metadata", "name") == state.join.Name })
	if err := check(); err != nil {
		t.Fatal(err)
	}
	state.volume["status"] = attached
	if check() == nil {
		t.Fatal("the claim was released while its volume was attached")
	}
}

func TestStandbyRebuildWaitsForTheMemberThatFollowsTheEviction(t *testing.T) {
	state := reusedMemberFixture(t)
	if member, err := readCNPGNewMember(t.Context(), &state.journal); err != nil || member != state.join {
		t.Fatalf("new member = %v, %v", member, err)
	}
	valueObject(state.member(), "metadata")["uid"] = state.journal.record.Original.Consumer.UID
	if _, err := readCNPGNewMember(t.Context(), &state.journal); err == nil {
		t.Fatal("the evicted member was taken for its successor")
	}
	state.pods = slices.DeleteFunc(state.pods, func(pod object) bool { return text(pod, "metadata", "name") == state.join.Name })
	if _, err := readCNPGNewMember(t.Context(), &state.journal); err == nil {
		t.Fatal("a detached claim was accepted before the operator chose a name")
	}
}

func TestReusedDatabaseMemberCountsAsReadyOnlyWhileItExists(t *testing.T) {
	state := reusedMemberFixture(t)
	profile, _ := cnpgStandbyTransition(state.cluster)
	for _, test := range []struct {
		ready  int
		exists bool
		want   bool
	}{{profile.Instances, true, true}, {profile.Instances - 1, true, true}, {profile.Instances - 2, true, false},
		{profile.Instances, false, false}, {profile.Instances - 1, false, true}} {
		valueObject(state.cluster, "status")["readyInstances"] = float64(test.ready)
		observation, _, err := observeUmamiUnchangedPeers(t.Context(), &state.journal)
		if err != nil || !observation.umamiReusedMember {
			t.Fatal("the reused member was not seen:", err)
		}
		observation.umamiReusedMember = test.exists
		if _, err = verifiedUmamiStandbyRoster(observation); (err == nil) != test.want {
			t.Errorf("%d ready, member exists %t: %v", test.ready, test.exists, err)
		}
	}
}

func TestReusedDatabaseNameCanBeReleasedByTheEvictingRun(t *testing.T) {
	record := reusedMemberFixture(t).journal.record
	evicting := umamiReplacementOwner{Run: record.Run, Source: record.Source}
	later := umamiReplacementOwner{Run: "300", Source: "3333333333333333333333333333333333333333"}
	name := record.Original.Consumer.Name
	for _, test := range []struct {
		join  string
		uid   string
		owner umamiReplacementOwner
		want  bool
	}{
		{name, reusedMemberUID, evicting, true},
		{name, reusedMemberUID, later, true},
		{name, reusedMemberUID, umamiReplacementOwner{Run: record.Run, Source: later.Source}, false},
		{name, record.Original.Consumer.UID, evicting, false},
		{name + "-join", reusedMemberUID, evicting, false},
		{name + "-join", reusedMemberUID, later, true},
		{"umami-db-9", reusedMemberUID, later, false},
	} {
		next := record
		next.Phase = umamiNameFencePending
		next.NameRelease = &umamiStandbyNameRelease{Owner: test.owner, Join: benchmarkResource{test.join, "umami", test.uid}}
		if err := verifyUmamiReplacementTransition(record, next); (err == nil) != test.want {
			t.Errorf("%s by run %s: %v, want accepted %t", test.join, test.owner.Run, err, test.want)
		}
	}
}
