package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const archivedClickHouseStageUID = "9fc4084d-51b9-4ebe-9f50-d8d53a54b04b"
const archivedClickHouseCutoverUID = "b9de7c2d-2f76-4cb7-8281-5d10ee93c0a3"

func TestClickHouseArchiveRequiresExactReviewedDispatch(t *testing.T) {
	env := dispatchFixture()
	env["LONGHORN_V2_NODE"] = ""
	env["LONGHORN_V2_OPERATION"] = corootClickHouseStageArchiveOperation
	approval := strings.Join([]string{corootClickHouseStageArchiveOperation, "1", "4567", archivedClickHouseStageUID, archivedClickHouseCutoverUID}, ":")
	env["LONGHORN_V2_CONFIRM"] = approval
	getenv := func(key string) string { return env[key] }
	scope, err := authorizeCorootClickHouseStageArchive(getenv)
	want := corootClickHouseStageArchiveInput{ordinal: "1", rollbackRun: "4567", stageUID: archivedClickHouseStageUID, cutoverUID: archivedClickHouseCutoverUID}
	if err != nil || scope != want {
		t.Fatalf("exact protected scope was rejected: %v", err)
	}
	for key, bad := range map[string]string{
		"GITHUB_RUN_ATTEMPT":   "2",
		"GITHUB_REF":           "refs/heads/candidate",
		"GITHUB_RUN_ID":        scope.rollbackRun,
		"LONGHORN_V2_NODE":     "prod-worker-1",
		"LONGHORN_V2_DATABASE": "clickhouse",
		"LONGHORN_V2_CONFIRM":  strings.Replace(approval, archivedClickHouseCutoverUID, archivedClickHouseStageUID, 1),
	} {
		before := env[key]
		env[key] = bad
		if _, err := authorizeCorootClickHouseStageArchive(getenv); err == nil {
			t.Errorf("archive accepted invalid %s", key)
		}
		env[key] = before
	}
}

func TestClickHouseArchiveBindsUnusedTerminalRollback(t *testing.T) {
	record := clickHouseCutoverFixture(t)
	record.AttemptRun = "12345678903"
	record.AttemptSource = strings.Repeat("c", 40)
	record.Rollback = "source-ready"
	scope := corootClickHouseStageArchiveInput{
		ordinal: "0", rollbackRun: record.AttemptRun, stageUID: archivedClickHouseStageUID, cutoverUID: archivedClickHouseCutoverUID,
	}
	_, _, name := scope.names()
	encode := func(r corootClickHouseCutoverRecord) string {
		t.Helper()
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	archive := func(r corootClickHouseCutoverRecord) object {
		return object{
			"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
			"metadata": object{"name": name, "namespace": "longhorn-system", "uid": "cc31c297-409b-452f-b347-6d3c655f652e", "resourceVersion": "561"},
			"data":     object{"record": encode(r), "stageJournalUID": scope.stageUID, "cutoverJournalUID": scope.cutoverUID},
		}
	}
	got, err := scope.readArchive(archive(record))
	if err != nil || got != record {
		t.Fatalf("preserved stage was rejected: %v", err)
	}
	stageName, cutoverName, _ := scope.names()
	stageRaw, err := json.Marshal(record.Stage)
	if err != nil {
		t.Fatal(err)
	}
	journal := func(name, uid, owner, raw string) object {
		return object{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": object{"name": name, "namespace": "longhorn-system", "uid": uid, "resourceVersion": "342",
				"annotations": object{corootClickHouseCopyOwner: owner}},
			"data": object{"record": raw},
		}
	}
	liveStage := journal(stageName, scope.stageUID, record.Stage.Run+":"+record.Stage.Source, string(stageRaw))
	liveCutover := journal(cutoverName, scope.cutoverUID, record.Run+":"+record.Source, encode(record))
	replacement := journal(stageName, "df818952-84bb-454d-bc74-81700c072072", record.Stage.Run+":"+record.Stage.Source, string(stageRaw))
	for _, state := range []struct {
		name                  string
		saved, cutover, stage object
		ok                    bool
	}{
		{"first archive", nil, liveCutover, liveStage, true},
		{"retry after cutover removal", archive(record), nil, liveStage, true},
		{"retry after both names are released", archive(record), nil, nil, true},
		{"remaining stage has no archive", nil, nil, liveStage, false},
		{"stage disappeared before cutover", archive(record), liveCutover, nil, false},
		{"new stage owns the name now", archive(record), nil, replacement, false},
	} {
		t.Run(state.name, func(t *testing.T) {
			got, err := scope.readRecords(state.saved, state.cutover, state.stage)
			if (err == nil) != state.ok || (state.ok && got != record) {
				t.Fatalf("unexpected archive resumption verdict: %v", err)
			}
		})
	}
	for label, mutate := range map[string]func(object){
		"mutable archive": func(o object) { o["immutable"] = false },
		"changed stage": func(o object) {
			valueObject(o, "data")["stageJournalUID"] = "df818952-84bb-454d-bc74-81700c072072"
		},
		"changed cutover": func(o object) {
			valueObject(o, "data")["cutoverJournalUID"] = "df818952-84bb-454d-bc74-81700c072072"
		},
		"rollback interrupted": func(o object) {
			r := record
			r.Rollback = "requested"
			valueObject(o, "data")["record"] = encode(r)
		},
		"different rollback run": func(o object) {
			r := record
			r.AttemptRun = "12345678904"
			valueObject(o, "data")["record"] = encode(r)
		},
		"copy could already have started": func(o object) {
			r := record
			r.StopRequestedAt = "2026-01-02T03:04:05Z"
			valueObject(o, "data")["record"] = encode(r)
		},
		"unsettled controls": func(o object) {
			r := record
			r.Creating = "pod-policy-created"
			valueObject(o, "data")["record"] = encode(r)
		},
	} {
		t.Run(label, func(t *testing.T) {
			actual := archive(record)
			mutate(actual)
			if _, err := scope.readArchive(actual); err == nil {
				t.Fatal("unsafe archive accepted")
			}
		})
	}
}

func TestReleaseClickHouseStageJournalDeletesOnlyObservedMetadata(t *testing.T) {
	const name = "longhorn-v2-coroot-clickhouse-1"
	source := strings.Repeat("a", 40)
	journal := object{"metadata": object{"name": name, "uid": archivedClickHouseStageUID, "resourceVersion": "342"}}
	for _, conflict := range []bool{false, true} {
		var deleted, readBack bool
		c := client{
			context: "admin@prod",
			run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				command := strings.Join(args, " ")
				switch {
				case program == "git" && strings.HasSuffix(command, "refs/heads/main"):
					return []byte(source + "\trefs/heads/main\n"), nil
				case program == "kubectl" && strings.Contains(command, "delete --raw=/api/v1/namespaces/longhorn-system/configmaps/"+name+" "):
					deleted = true
					var options object
					if json.Unmarshal(data, &options) != nil || text(options, "propagationPolicy") != "Orphan" ||
						text(options, "preconditions", "uid") != archivedClickHouseStageUID ||
						text(options, "preconditions", "resourceVersion") != "342" {
						t.Fatalf("journal deletion lacked exact preconditions: %s", data)
					}
					if conflict {
						return nil, errors.New("fixture: journal precondition failed")
					}
					return nil, nil
				case program == "kubectl" && strings.Contains(command, "get configmap "+name+" "):
					readBack = true
					return nil, nil // kubectl --ignore-not-found
				default:
					t.Fatalf("unexpected command or storage mutation: %s %s", program, command)
					return nil, nil
				}
			},
		}
		err := releaseCorootClickHouseStageJournal(t.Context(), c, source, name, journal)
		if !deleted || (err != nil) != conflict || readBack == conflict {
			t.Fatalf("conflict=%t, attempted=%t, readback=%t, err=%v", conflict, deleted, readBack, err)
		}
	}
}

func TestClickHouseArchiveAllowsRestartedMembersOnUnchangedStorage(t *testing.T) {
	before := clickHousePlanFixture()
	pv := "pvc-88888888-8888-4888-8888-888888888888"
	before.Members[1].Volume = providerVolumeClaim{}
	before.Members[1].V2 = corootClickHouseV2Binding{
		Claim:   benchmarkResource{Name: "data-" + before.Members[1].Pod.Name, Namespace: corootClickHouseNamespace, UID: "88888888-8888-4888-8888-888888888888"},
		PV:      benchmarkResource{Name: pv, UID: "99999999-9999-4999-8999-999999999999"},
		Volume:  benchmarkResource{Name: pv, Namespace: "longhorn-system", UID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"},
		Cutover: benchmarkResource{Name: "longhorn-v2-coroot-clickhouse-cutover-1", Namespace: "longhorn-system", UID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"},
	}
	restarted := before
	for ordinal := range restarted.Members {
		restarted.Members[ordinal].Pod.UID = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
		restarted.Members[ordinal].Process.StartedAt = "2026-12-24T09:00:00Z"
	}
	if !restarted.preserves(before) {
		t.Fatal("a restarted member on unchanged storage must stay archivable")
	}
	for name, change := range map[string]func(*corootClickHouseSourceSet){
		"provider disk": func(s *corootClickHouseSourceSet) { s.Members[0].Volume.Handle = "999" },
		"V2 volume": func(s *corootClickHouseSourceSet) {
			s.Members[1].V2.Volume.UID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
		},
		"V2 member not on V2": func(s *corootClickHouseSourceSet) { s.Members[1].V2 = corootClickHouseV2Binding{} },
		"controller":          func(s *corootClickHouseSourceSet) { s.Controller.UID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc" },
		"generation":          func(s *corootClickHouseSourceSet) { s.Generation++ },
		"revision":            func(s *corootClickHouseSourceSet) { s.Revision += "x" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := restarted
			change(&changed)
			if changed.preserves(before) {
				t.Fatal("changed storage or identity must hold the archive")
			}
		})
	}
}
