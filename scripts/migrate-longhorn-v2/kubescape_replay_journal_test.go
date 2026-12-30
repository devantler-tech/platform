package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func kubescapeReplayJournalFixture(t *testing.T) (kubescapeReplayRecord, kubescapeReplayAssets) {
	t.Helper()
	archive, before, after := kubescapeReplayWitnessFixture()
	_, _, helper, verifier, _ := kubescapeReplayAssetsFixture()
	req := kubescapeReplayRequest{
		Run: kubescapeReplayTestRun, Source: strings.Repeat("a", 40), PlatformDigest: "sha256:" + strings.Repeat("b", 64),
		Verifier: kubescapeVerifierRelease{Source: strings.Repeat("f", 40), Index: strings.TrimPrefix(verifier, kubescapeVerifierRepository), Manifest: "sha256:" + strings.Repeat("c", 64)},
		BeforeID: kubescapeWitnessFixtureID("83881", 170), AfterID: kubescapeWitnessFixtureID("83882", 171),
		Before: before, After: after,
	}
	var err error
	req.Confirmation, err = req.verifiedConfirmation(archive)
	if err != nil {
		t.Fatal(err)
	}
	record := kubescapeReplayRecord{
		Request: req, Archive: archive,
		Runtime:  nativeRestoreVeleroEpoch{Digest: strings.TrimPrefix(helper, "docker.io/velero/velero@sha256:")},
		Storage:  cnpgStorageEnvironment{Disks: make([]cnpgRecoveryDiskBinding, 3)},
		Executor: kubescapeReplayTestExecutor, Assets: []benchmarkResource{},
	}
	assets, err := prepareKubescapeArchiveReplay(req.Run, archive, before, after, helper, verifier, record.Executor)
	if err != nil {
		t.Fatal(err)
	}
	return record, assets
}

func kubescapeReplayCompletedFixture(t *testing.T) kubescapeReplayRecord {
	t.Helper()
	r, a := kubescapeReplayJournalFixture(t)
	for i, asset := range kubescapeReplayAssetList(a, rustFSFixtureUID(151)) {
		r.Assets = append(r.Assets, benchmarkResource{
			Name: text(asset.manifest, "metadata", "name"), Namespace: text(asset.manifest, "metadata", "namespace"), UID: rustFSFixtureUID(151 + i),
		})
	}
	restore := r.asset("restore")
	pvName := "pvc-" + r.asset("claim").UID
	r.Attachment = &kubescapeReplayAttachment{
		Pod:    benchmarkResource{Name: r.Archive.Source.Pod.Name, Namespace: restore.Name, UID: rustFSFixtureUID(171)},
		Node:   benchmarkResource{Name: "worker-a", UID: rustFSFixtureUID(172)},
		PV:     benchmarkResource{Name: pvName, UID: rustFSFixtureUID(173)},
		Volume: benchmarkResource{Name: pvName, Namespace: "longhorn-system", UID: rustFSFixtureUID(174)},
	}
	r.Result = &benchmarkResource{Name: restore.Name + "-data", Namespace: "velero", UID: rustFSFixtureUID(175)}
	return r
}

func TestKubescapeReplayJournalLeavesAnUncertainCreateForRecovery(t *testing.T) {
	record, assets := kubescapeReplayJournalFixture(t)
	req := record.Request
	for _, test := range []struct {
		name        string
		role        string
		loseCreate  bool
		wantPending string
		wantAsset   bool
	}{
		{name: "records returned resource identity", role: "policy", wantAsset: true},
		{name: "lost reply preserves intent without adopting the object", role: "policy", loseCreate: true, wantPending: "policy"},
		{name: "binding cannot precede policy", role: "binding"},
	} {
		t.Run(test.name, func(t *testing.T) {
			manifest, err := record.manifest()
			if err != nil {
				t.Fatal(err)
			}
			meta := valueObject(manifest, "metadata")
			meta["uid"], meta["resourceVersion"] = rustFSFixtureUID(113), "23"
			j := kubescapeReplayJournal{ID: benchmarkIdentity(manifest), Record: record}
			var created object
			calls := []string{}
			c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(req.Source + "\trefs/heads/main\n"), nil
				}
				if program != "kubectl" || len(args) < 4 || args[0] != "--context=admin@prod" {
					t.Fatalf("unexpected external command: %s %v", program, args)
				}
				switch args[2] {
				case "get":
					if args[3] == "configmap" && args[4] == j.ID.Name {
						return json.Marshal(manifest)
					}
					if args[3] == keeperPolicyKind {
						if created == nil {
							return nil, nil
						}
						return json.Marshal(created)
					}
				case "patch":
					var patch []object
					if args[3] != "configmap" || args[4] != j.ID.Name || json.Unmarshal(input, &patch) != nil ||
						len(patch) != 4 || text(patch[0], "value") != j.ID.UID || text(patch[1], "value") != text(manifest, "metadata", "resourceVersion") ||
						text(patch[2], "path") != "/data/record" || text(patch[2], "value") != text(manifest, "data", "record") ||
						text(patch[3], "path") != "/data/record" {
						t.Fatalf("unconditional journal update: %v", args)
					}
					valueObject(manifest, "data")["record"] = text(patch[3], "value")
					var saved kubescapeReplayRecord
					if err := json.Unmarshal([]byte(text(manifest, "data", "record")), &saved); err != nil {
						t.Fatal(err)
					}
					calls = append(calls, "journal:"+saved.Pending)
					return nil, nil
				case "create":
					calls = append(calls, "create")
					if err := json.Unmarshal(input, &created); err != nil {
						t.Fatal(err)
					}
					meta := valueObject(created, "metadata")
					meta["uid"], meta["resourceVersion"] = rustFSFixtureUID(114), "24"
					if test.loseCreate {
						return nil, errors.New("the response was lost")
					}
					return json.Marshal(created)
				}
				return nil, errors.New("unexpected fixture request")
			}}
			// The journal refuses an expired archive, so this happens at the time of the archive.
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(record.Archive.Completes.Add(time.Hour)))
				err = j.createAsset(t.Context(), c, assets, test.role)
			})
			if (err == nil) != test.wantAsset || j.Record.Pending != test.wantPending || (j.Record.asset("policy").UID != "") != test.wantAsset {
				t.Fatalf("result did not preserve the exact attempt: pending=%q err=%v", j.Record.Pending, err)
			}
			var want []string
			if test.role == "policy" {
				want = []string{"journal:policy", "create"}
				if test.wantAsset {
					want = append(want, "journal:")
				}
			}
			if !slices.Equal(calls, want) {
				t.Fatalf("writes = %v, want %v", calls, want)
			}
		})
	}
}

func TestKubescapeReplayJournalRequiresTheRecordedV2AttachmentBeforeAResult(t *testing.T) {
	for _, test := range []struct {
		name  string
		alter func(*kubescapeReplayRecord)
		want  bool
	}{
		{name: "verified attachment and transfer", want: true},
		{name: "attachment recorded while the transfer is running", want: true, alter: func(r *kubescapeReplayRecord) { r.Result = nil }},
		{name: "result without native attachment", alter: func(r *kubescapeReplayRecord) { r.Attachment = nil }},
		{name: "result before Restore exists", alter: func(r *kubescapeReplayRecord) { r.Assets = r.Assets[:len(r.Assets)-1] }},
		{name: "reused serving PV", alter: func(r *kubescapeReplayRecord) { r.Attachment.PV.UID = r.Archive.Storage.PV.UID }},
		{name: "unrelated claim backend", alter: func(r *kubescapeReplayRecord) { r.Attachment.PV.Name = "pvc-" + rustFSFixtureUID(150) }},
		{name: "reused resource identity", alter: func(r *kubescapeReplayRecord) { r.Result.UID = r.asset("witness").UID }},
		{name: "backup transfer used as restore result", alter: func(r *kubescapeReplayRecord) { r.Result.UID = r.Archive.Source.Backup.Transfer.UID }},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := kubescapeReplayCompletedFixture(t)
			if test.alter != nil {
				test.alter(&r)
			}
			if _, err := r.manifest(); (err == nil) != test.want {
				t.Fatalf("journal validation: %v, want accepted=%t", err, test.want)
			}
		})
	}
}

func TestKubescapeReplayAuthorizationBindsTheProtectedRunAndConfirmation(t *testing.T) {
	request := kubescapeReplayRequest{
		Run: kubescapeReplayTestRun, Source: strings.Repeat("a", 40), Confirmation: strings.Repeat("b", 64),
	}
	env := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"GITHUB_SHA":          request.Source, "GITHUB_RUN_ID": request.Run,
		"LONGHORN_V2_OPERATION": kubescapeReplayRestoreOperation, "LONGHORN_V2_CONFIRM": kubescapeReplayRestoreOperation + ":" + request.Confirmation,
	}
	read := func(key string) string { return env[key] }
	if err := authorizeKubescapeReplay(read, request); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"GITHUB_SHA", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT", "GITHUB_WORKFLOW_REF", "LONGHORN_V2_CONFIRM", "LONGHORN_V2_NODE"} {
		original := env[key]
		env[key] = "changed"
		if err := authorizeKubescapeReplay(read, request); err == nil {
			t.Errorf("a changed %s authorized archive retrieval", key)
		}
		env[key] = original
	}
}
