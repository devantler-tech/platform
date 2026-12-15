package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestActualBudgetOffsiteReclaimKeepsRetainUntilTheExactClaimIsReleased(t *testing.T) {
	archiveExpired := errors.New("archive expired in test")
	lostResponse := errors.New("PVC delete response was lost")
	for _, trial := range []struct {
		name                     string
		expireAt                 int
		alreadyReleased          bool
		alreadyReclaiming        bool
		loseDeleteReply, rebound bool
		wantWrites               []string
		wantError                error
	}{
		{name: "expiry before exact claim deletion", expireAt: 1, wantError: archiveExpired},
		{name: "response lost after PVC deletion", loseDeleteReply: true, wantWrites: []string{"claim delete"}, wantError: lostResponse},
		{name: "expiry after release", expireAt: 2, wantWrites: []string{"claim delete"}, wantError: archiveExpired},
		{name: "released volume remains retained on expired retry", alreadyReleased: true, expireAt: 1, wantError: archiveExpired},
		{name: "live archive releases before reclaim", wantWrites: []string{"claim delete", "policy delete"}},
		{name: "retry resumes an exact released volume", alreadyReleased: true, wantWrites: []string{"policy delete"}},
		{name: "retry observes prior authorized CSI reclaim", alreadyReleased: true, alreadyReclaiming: true, expireAt: 1},
		{name: "new claim reference blocks reclaim", alreadyReleased: true, rebound: true, wantError: errActualBudgetOffsiteSource},
	} {
		t.Run(trial.name, func(t *testing.T) {
			attempt := actualBudgetOffsiteRecoveryFixture(t)
			claimID := attempt.asset("claim")
			pvName := "pvc-" + claimID.UID
			storage := filesystemReplayStorage{
				Claim:  claimID,
				Pod:    benchmarkResource{Name: attempt.Observation.Archived.Pod.Name, Namespace: claimID.Namespace},
				PV:     benchmarkResource{Name: pvName, UID: rustFSFixtureUID(52)},
				Volume: benchmarkResource{Name: pvName, Namespace: "longhorn-system", UID: rustFSFixtureUID(53)},
			}
			claim := object{"metadata": object{"name": claimID.Name, "namespace": claimID.Namespace, "uid": claimID.UID, "resourceVersion": "1"}}
			pv := rustFSObject("v1", "PersistentVolume", "", pvName, 52, object{
				"claimRef":                      object{"name": claimID.Name, "namespace": claimID.Namespace, "uid": claimID.UID},
				"persistentVolumeReclaimPolicy": "Retain", "storageClassName": "longhorn-v2", "volumeMode": "Filesystem",
				"accessModes": []any{"ReadWriteOnce"}, "csi": object{"driver": "driver.longhorn.io", "volumeHandle": pvName},
			}, object{"phase": "Bound"})
			volume := rustFSObject("longhorn.io/v1beta2", "Volume", "longhorn-system", pvName, 53,
				object{"dataEngine": "v2"}, object{"state": "detached"})
			ticket := rustFSObject("longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system", pvName, 54,
				object{"volume": pvName}, nil)
			valueObject(ticket, "metadata")["ownerReferences"] = []any{
				object{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "name": pvName, "uid": storage.Volume.UID},
			}
			release := func() {
				claim = nil
				valueObject(pv, "metadata")["resourceVersion"] = "33"
				valueObject(pv, "status")["phase"] = "Released"
			}
			if trial.alreadyReleased {
				release()
			}
			if trial.alreadyReclaiming {
				valueObject(pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
			}
			expiry := time.Now().Add(time.Hour)
			archiveReads := 0
			var writes []string
			c := client{context: "admin@prod", run: func(ctx context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(attempt.Source + "\trefs/heads/main\n"), nil
				}
				if program != "kubectl" || len(args) < 4 {
					t.Fatalf("unexpected command %s %v", program, args)
				}
				switch args[2] {
				case "delete":
					path := "--raw=/api/v1/namespaces/" + claimID.Namespace + "/persistentvolumeclaims/" + claimID.Name
					var options object
					deadline, bounded := ctx.Deadline()
					if !slices.Contains(args, path) || json.Unmarshal(data, &options) != nil ||
						text(options, "preconditions", "uid") != claimID.UID || text(options, "preconditions", "resourceVersion") != "1" ||
						text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" || !bounded || !deadline.Equal(expiry) || archiveReads != 1 {
						t.Fatal("PVC release was not retained, archive-bound and identity-conditional")
					}
					writes = append(writes, "claim delete")
					release()
					if trial.loseDeleteReply {
						return nil, lostResponse
					}
					return nil, nil
				case "patch":
					var got []object
					want := append(identityTests(pv),
						object{"op": "test", "path": "/spec/claimRef", "value": valueObject(pv, "spec", "claimRef")},
						object{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Retain"},
						object{"op": "replace", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Delete"})
					deadline, bounded := ctx.Deadline()
					if !slices.Contains(args, "persistentvolume") || !slices.Contains(args, pvName) || claim != nil ||
						text(pv, "status", "phase") != "Released" || json.Unmarshal(data, &got) != nil || !recoveryJSONEqual(got, want) ||
						!bounded || !deadline.Equal(expiry.Add(-time.Minute)) {
						t.Fatal("reclaim was not permitted on the exact released PV")
					}
					writes = append(writes, "policy delete")
					pv, volume, ticket = nil, nil, nil
					return nil, nil
				case "get":
					switch args[3] {
					case "persistentvolumeclaim":
						if claim == nil {
							return nil, nil
						}
						return json.Marshal(claim)
					case "persistentvolumeclaims":
						if trial.rebound {
							other := rustFSObject("v1", "PersistentVolumeClaim", "other", "claim", 55,
								object{"volumeName": pvName}, nil)
							return json.Marshal(object{"items": []object{other}})
						}
					case "persistentvolumes":
						if pv != nil {
							result, err := json.Marshal(object{"items": []object{pv}})
							if trial.alreadyReclaiming {
								pv, volume, ticket = nil, nil, nil
							}
							return result, err
						}
					case "pod":
						return nil, nil
					case "volumes.longhorn.io":
						if volume != nil {
							return json.Marshal(volume)
						}
					case "volumeattachments.longhorn.io":
						if ticket != nil {
							return json.Marshal(ticket)
						}
					}
					return []byte(`{"items":[]}`), nil
				}
				t.Fatalf("unexpected adapter request %v", args)
				return nil, nil
			}}
			err := reclaimActualBudgetOffsiteScratch(t.Context(), c, attempt.Source, storage, func(_ context.Context, policy string) (object, object, error) {
				if pv == nil || claim == nil || policy != "Retain" {
					t.Fatal("bound admission reached an inappropriate scratch state")
				}
				return pv, claim, nil
			}, func(context.Context) (time.Time, error) {
				archiveReads++
				if archiveReads == trial.expireAt {
					return time.Time{}, archiveExpired
				}
				if claim == nil {
					return expiry.Add(-time.Minute), nil
				}
				return expiry, nil
			})
			if !errors.Is(err, trial.wantError) || !slices.Equal(writes, trial.wantWrites) {
				t.Fatalf("writes = %v, error = %v; want %v / %v", writes, err, trial.wantWrites, trial.wantError)
			}
			if trial.wantError != nil && (pv == nil || volume == nil || text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain") {
				t.Fatal("interrupted reclaim lost the retained V2 volume")
			}
		})
	}
}
