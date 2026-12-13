package main

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func TestReleasedV1ArchiveUsesTheAdmittedSizeThroughoutDestinationReadback(t *testing.T) {
	for _, profile := range []struct {
		namespace, claim, capacity string
		sourceGiB, backendGiB      int64
	}{
		{"wedding-app", "wedding-db-1", "2Gi", 2, 2},
		{"umami", "umami-db-1", "5Gi", 5, 5},
		{"observability", "coroot-db-1", "10Gi", 10, 10},
		{"observability", "coroot-db-2", "10Gi", 10, 2},
	} {
		t.Run(profile.claim, func(t *testing.T) {
			original := releasedArchiveFixture()
			claimRef := valueObject(original.pv, "spec", "claimRef")
			claimRef["namespace"], claimRef["name"] = profile.namespace, profile.claim
			valueObject(original.pv, "spec")["storageClassName"] = "longhorn-wffc"
			valueObject(original.pv, "spec", "capacity")["storage"] = profile.capacity
			valueObject(original.volume, "spec")["size"] = strconv.FormatInt(profile.sourceGiB<<30, 10)
			observed, err := bindDetachedV1Source(original.pv, nil, original.volume, original.tickets, original.pods, original.attachments)
			if err != nil {
				t.Fatal(err)
			}
			source, err := newReleasedV1Archive(original.pv, nil, original.volume, original.tickets, original.attachments, observed.Digest)
			if err != nil || (!source.weddingSource() && !source.databaseSource()) {
				t.Fatalf("invalid admitted archive fixture: %v", err)
			}
			f := newRecoveredStorageFixture(t)
			const nodeName = "prod-worker-1"
			valueObject(f.engine, "spec")["nodeID"] = nodeName
			valueObject(f.volume, "status")["currentNodeID"] = nodeName
			sha := strings.Repeat("a", 40)
			record := releasedV1ArchiveRecord{Run: "123", Source: sha, Node: nodeName, SourceVolume: source,
				PV: benchmarkIdentity(f.pv), Volume: benchmarkIdentity(f.volume)}
			a, err := record.assets()
			if err != nil {
				t.Fatal(err)
			}
			target := a.destination()
			targetMeta := valueObject(target, "metadata")
			targetMeta["uid"], targetMeta["resourceVersion"] = text(f.claim, "metadata", "uid"), "10"
			valueObject(target, "spec")["volumeName"] = record.PV.Name
			target["status"] = object{"phase": "Bound", "capacity": object{"storage": profile.capacity}}
			record.Destination = benchmarkIdentity(target)
			ref := valueObject(f.pv, "spec", "claimRef")
			ref["namespace"], ref["name"] = a.scope(), record.Destination.Name
			valueObject(f.pv, "spec", "capacity")["storage"] = profile.capacity
			status := valueObject(f.volume, "status", "kubernetesStatus")
			status["namespace"], status["pvcName"] = a.scope(), record.Destination.Name
			backendBytes := strconv.FormatInt(profile.backendGiB<<30, 10)
			valueObject(f.volume, "spec")["size"] = backendBytes
			for _, replica := range f.replicas {
				valueObject(replica, "spec")["volumeSize"] = backendBytes
			}

			initializer := a.initializePod()
			meta := valueObject(initializer, "metadata")
			meta["uid"], meta["resourceVersion"] = text(f.pod, "metadata", "uid"), "10"
			valueObject(initializer, "spec")["nodeName"] = nodeName
			initializer["status"] = object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}},
				"containerStatuses": []any{object{"name": "archive", "imageID": releasedV1ArchiveImage, "restartCount": 0}}}
			record.Initializer = benchmarkIdentity(initializer)
			node := object{"apiVersion": "v1", "kind": "Node", "metadata": object{
				"name": nodeName, "uid": text(f.pod, "metadata", "uid"), "resourceVersion": "10",
				"labels": object{"kubernetes.io/hostname": nodeName}}}

			oldClaim, err := source.claim(a.scope(), a.owner())
			if err != nil {
				t.Fatal(err)
			}
			valueObject(oldClaim, "metadata")["uid"], valueObject(oldClaim, "metadata")["resourceVersion"] = archiveFixtureClaimUID, "10"
			oldClaim["status"] = object{"phase": "Pending"}
			changes, err := source.bindChanges(original.pv, oldClaim, a.scope(), a.owner())
			if err != nil {
				t.Fatal(err)
			}
			oldClaim["status"] = object{"phase": "Bound"}
			record.TemporaryClaim = benchmarkIdentity(oldClaim)
			valueObject(original.pv, "spec")["claimRef"] = changes[len(changes)-1]["value"]
			valueObject(original.pv, "status")["phase"] = "Bound"
			valueObject(original.volume, "spec")["nodeID"] = nodeName
			original.volume["status"] = object{"state": "attached", "robustness": "healthy", "currentNodeID": nodeName}
			tickets := object{"apiVersion": "longhorn.io/v1beta2", "kind": "VolumeAttachment",
				"metadata": object{"name": record.Volume.Name, "namespace": "longhorn-system",
					"uid": source.TicketUID, "resourceVersion": "10"},
				"spec":   object{"volume": record.Volume.Name, "attachmentTickets": object{}},
				"status": object{"attachmentTicketStatuses": object{}}}
			resources := map[string]any{
				"node/" + nodeName: node, "pod/" + record.Initializer.Name: initializer,
				"persistentvolumeclaim/" + releasedV1ArchiveDestination: target, "persistentvolumeclaim/" + releasedV1ArchiveClaim: oldClaim,
				"persistentvolume/" + record.PV.Name: f.pv, "persistentvolume/" + source.PVName: original.pv,
				"volumes.longhorn.io/" + record.Volume.Name: f.volume, "volumes.longhorn.io/" + source.PVName: original.volume,
				"engines.longhorn.io/--output=json":                   object{"items": []object{f.engine}},
				"replicas.longhorn.io/--output=json":                  object{"items": f.replicas},
				"volumeattachments.longhorn.io/" + record.Volume.Name: tickets,
				"volumeattachments.storage.k8s.io/--output=json":      object{"items": []object{}},
			}
			c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
				if program == "kubectl" && args[2] == "logs" && args[3] == record.Initializer.Name {
					return []byte("RELEASED_V1_ARCHIVE_DESTINATION=READY\n"), nil
				}
				if program != "kubectl" || args[2] != "get" {
					t.Fatalf("unexpected command %s %v", program, args)
				}
				item, ok := resources[args[3]+"/"+args[4]]
				if !ok {
					t.Fatalf("unexpected read %v", args)
				}
				return json.Marshal(item)
			}}
			disks := f.p.record.Storage.Disks
			_, _, stageErr := c.readReleasedV1ArchiveStaging(t.Context(), record, record.Destination, record.Initializer, disks)
			copyErr := c.verifyReleasedV1ArchiveCopyStorage(t.Context(), a, record, disks)
			f.volume["status"] = object{"state": "detached"}
			detachErr := c.verifyReleasedV1ArchiveDetached(t.Context(), record)
			qualified := profile.sourceGiB == profile.backendGiB
			if (stageErr == nil) != qualified || (copyErr == nil) != qualified || (detachErr == nil) != qualified {
				t.Errorf("source %d GiB and backend %d GiB: staging=%v copying=%v detached=%v", profile.sourceGiB, profile.backendGiB, stageErr, copyErr, detachErr)
			}
		})
	}
}
