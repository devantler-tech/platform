package main

import "testing"

func clickHousePlanFixture() corootClickHouseSourceSet {
	return corootClickHouseSourceSet{
		Controller: benchmarkResource{
			Name: corootClickHouseController, Namespace: corootClickHouseNamespace,
			UID: "11111111-1111-4111-8111-111111111111",
		},
		Generation: 5, Revision: "clickhouse-rev",
		Members: [2]corootClickHouseSource{
			{
				Pod: benchmarkResource{
					Name: corootClickHouseController + "-0", Namespace: corootClickHouseNamespace,
					UID: "22222222-2222-4222-8222-222222222222",
				},
				Node: "prod-worker-1",
				Volume: providerVolumeClaim{
					Namespace: corootClickHouseNamespace, Claim: "data-" + corootClickHouseController + "-0",
					ClaimUID: "33333333-3333-4333-8333-333333333333", PVUID: "44444444-4444-4444-8444-444444444444",
					PV: "source-0", Handle: "1234", RequestedBytes: 35 * recoveryGiB,
				},
				Process: corootClickHouseProcess{
					Container: "containerd://0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
					StartedAt: "2026-12-02T18:00:00Z",
				},
			},
			{
				Pod: benchmarkResource{
					Name: corootClickHouseController + "-1", Namespace: corootClickHouseNamespace,
					UID: "55555555-5555-4555-8555-555555555555",
				},
				Node: "prod-worker-2",
				Volume: providerVolumeClaim{
					Namespace: corootClickHouseNamespace, Claim: "data-" + corootClickHouseController + "-1",
					ClaimUID: "66666666-6666-4666-8666-666666666666", PVUID: "77777777-7777-4777-8777-777777777777",
					PV: "source-1", Handle: "1235", RequestedBytes: 35 * recoveryGiB,
				},
				Process: corootClickHouseProcess{
					Container: "containerd://abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
					StartedAt: "2026-12-02T18:05:00Z",
				},
			},
		},
	}
}

func TestCorootClickHouseCopyConfirmationBindsBothMembersAndOrdinal(t *testing.T) {
	before := clickHousePlanFixture()
	first, err := corootClickHouseCopyConfirmation(before, 0)
	if err != nil || !retentionDigest.MatchString(first) {
		t.Fatal("a complete exact two-member observation must produce a confirmation")
	}
	second, err := corootClickHouseCopyConfirmation(before, 1)
	if err != nil || first == second {
		t.Fatal("the confirmation must specify the selected member")
	}
	changed := before
	changed.Members[1].Process.Restarts++
	afterRestart, err := corootClickHouseCopyConfirmation(changed, 0)
	if err != nil || afterRestart == first {
		t.Fatal("a change to the surviving process must invalidate the confirmation")
	}
	changed.Members[1].Node = changed.Members[0].Node
	if _, err := corootClickHouseCopyConfirmation(changed, 0); err == nil {
		t.Fatal("two replicas on the same host do not establish an independent survivor")
	}
}
