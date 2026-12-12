package main

import (
	"strconv"
	"testing"
)

func TestCorootApplicationCutoverCannotStartTheSecondMemberEarly(t *testing.T) {
	first := corootApplicationCutoverPlanFixture(t).Stage
	if _, err := corootApplicationCutoverPeer(first, corootApplicationCutoverRecord{}); err == nil {
		t.Fatal("ordinal zero was admitted before a verified earlier V2 member")
	}
	first.Ordinal = 1
	peer, err := corootApplicationCutoverPeer(first, corootApplicationCutoverRecord{})
	if err != nil || peer != first.Before.Members[0].Pod {
		t.Fatal("the first member must preserve the untouched peer")
	}
}

func TestCorootApplicationCutoverRequiresBothDetachedReservations(t *testing.T) {
	first := corootApplicationCutoverPlanFixture(t).Stage
	const ns = corootApplicationNamespace
	peer := first.Before.Members[0]
	peer.Pod = benchmarkResource{Name: corootApplication + "-1", Namespace: ns, UID: rustFSFixtureUID(101)}
	peer.Node = benchmarkResource{Name: "prod-worker-2", UID: rustFSFixtureUID(102)}
	peer.Source.Claim, peer.Source.ClaimUID = "data-"+corootApplication+"-1", rustFSFixtureUID(103)
	peer.Source.PV, peer.Source.PVUID = "pvc-"+peer.Source.ClaimUID, rustFSFixtureUID(104)
	first.Before.Members[1] = peer
	digest, err := corootApplicationScope(first.Before)
	if err != nil {
		t.Fatal(err)
	}
	first.Confirmation = digest
	second := first
	second.Ordinal = 1
	second.Run, second.AttemptRun = strconv.FormatInt(71234567901, 10), strconv.FormatInt(71234567901, 10)
	second.Claim = benchmarkResource{Name: corootApplicationStageClaimPrefix + second.Run, Namespace: ns, UID: rustFSFixtureUID(105)}
	second.Pod = benchmarkResource{Name: "coroot-app-stage-" + second.AttemptRun, Namespace: ns, UID: rustFSFixtureUID(106)}
	second.PV = benchmarkResource{Name: "pvc-" + second.Claim.UID, UID: rustFSFixtureUID(107)}
	second.Volume = benchmarkResource{Name: second.PV.Name, Namespace: "longhorn-system", UID: rustFSFixtureUID(108)}
	both := [2]corootApplicationStageRecord{first, second}
	plan := corootApplicationCutoverPlanFixture(t)
	current := first.Before
	current.Members[0].Source.ClaimVersion = "881"
	if !corootApplicationCutoverReservationsMatch(current, both, plan.Run, plan.Source) {
		t.Fatal("two detached reservations for the serving pair were refused")
	}
	for _, trial := range []struct {
		name  string
		alter func(*corootApplicationSources, *[2]corootApplicationStageRecord)
	}{
		{"missing peer reservation", func(_ *corootApplicationSources, r *[2]corootApplicationStageRecord) {
			r[1] = corootApplicationStageRecord{}
		}},
		{"peer probe still attached", func(_ *corootApplicationSources, r *[2]corootApplicationStageRecord) {
			r[1].Phase = "reservation-verified"
		}},
		{"same volume UID", func(_ *corootApplicationSources, r *[2]corootApplicationStageRecord) {
			r[1].Volume.UID = r[0].Volume.UID
		}},
		{"changed source", func(s *corootApplicationSources, _ *[2]corootApplicationStageRecord) {
			s.Members[0].Source.PVUID = rustFSFixtureUID(109)
		}},
		{"changed controller", func(s *corootApplicationSources, _ *[2]corootApplicationStageRecord) {
			s.Controller.UID = rustFSFixtureUID(110)
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			observed, stages := current, both
			trial.alter(&observed, &stages)
			if corootApplicationCutoverReservationsMatch(observed, stages, plan.Run, plan.Source) {
				t.Fatal("unverified pair was qualified for production cutover")
			}
		})
	}
}
