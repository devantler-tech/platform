package main

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"slices"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const rustFSReplayJournalNamespace = "longhorn-system"

type rustFSReplayResource struct {
	Role     string
	Identity benchmarkResource
}

type rustFSReplayRecord struct {
	Run, Source, CutoverRun, Confirmation string
	Executor, HelperDigest                string
	Observation                           rustFSReplayObservation
	Resources                             []rustFSReplayResource
	Pending                               string
	Compared, Retiring, Retired           bool
}

type rustFSReplayJournal struct {
	identity benchmarkResource
	record   rustFSReplayRecord
}

var rustFSReplayResourceOrder = [...]string{
	"policy", "binding", "namespace", "network", "claim", "modifiers", "restore",
	"transfer-pod", "pv", "volume", "transfer", "credential", "reader",
}

func (r rustFSReplayRecord) resource(role string) benchmarkResource {
	for _, resource := range r.Resources {
		if resource.Role == role {
			return resource.Identity
		}
	}
	return benchmarkResource{}
}

func (r rustFSReplayRecord) valid() bool {
	digest, err := r.Observation.confirmation()
	if !validBenchmarkOwner(r.Run, r.Source) || !validCanonicalRunID(r.CutoverRun) || r.CutoverRun == r.Run ||
		err != nil || digest != r.Confirmation || !validCorootKeeperFenceUser(r.Executor) || r.Executor == openBaoAuditVeleroActor ||
		!retentionDigest.MatchString(r.HelperDigest) || !retentionDigest.MatchString(r.Observation.ObjectWitness) ||
		!stageResourceMatches(r.Observation.CopyJournal, rustFSCopyJournalName, rustFSReplayJournalNamespace) ||
		r.Observation.Pod != r.Observation.Archive.Pod || !stageResourceMatches(r.Observation.Claim, rustFSTarget, rustFSNamespace) ||
		r.Resources == nil || len(r.Resources) > len(rustFSReplayResourceOrder) {
		return false
	}
	if _, err := rustFSReplayAssets(r.Run, r.Observation.Archive, "docker.io/velero/velero@sha256:"+r.HelperDigest); err != nil {
		return false
	}
	if r.Pending != "" && (len(r.Resources) == len(rustFSReplayResourceOrder) ||
		r.Pending != rustFSReplayResourceOrder[len(r.Resources)] || !rustFSReplayCreates(r.Pending)) ||
		r.Compared && len(r.Resources) != len(rustFSReplayResourceOrder) ||
		r.Retiring && !r.Compared || r.Retired && !r.Retiring {
		return false
	}
	reserved := map[string]bool{
		r.Observation.CopyJournal.UID: true, r.Observation.Claim.UID: true, r.Observation.Pod.UID: true,
		r.Observation.Archive.Backup.Transfer.UID: true, r.Observation.Archive.Backup.Parent.UID: true,
		r.Observation.Archive.Backup.Repository.UID: true, r.Observation.Archive.Backup.Location.UID: true,
	}
	for i, resource := range r.Resources {
		if resource.Role != rustFSReplayResourceOrder[i] || reserved[resource.Identity.UID] || !r.matches(resource) {
			return false
		}
		reserved[resource.Identity.UID] = true
	}
	return true
}

func rustFSReplayCreates(role string) bool {
	switch role {
	case "policy", "binding", "namespace", "network", "claim", "modifiers", "restore", "credential", "reader":
		return true
	}
	return false
}

func (r rustFSReplayRecord) matches(resource rustFSReplayResource) bool {
	namespace := rustFSReplayNamespacePrefix + r.Run
	id := resource.Identity
	switch resource.Role {
	case "policy", "binding", "namespace":
		return stageResourceMatches(id, namespace, "")
	case "network":
		return stageResourceMatches(id, namespace, namespace)
	case "claim":
		return stageResourceMatches(id, rustFSReplayClaim, namespace)
	case "modifiers":
		return stageResourceMatches(id, namespace+"-modifiers", "velero")
	case "restore":
		return stageResourceMatches(id, namespace, "velero")
	case "transfer-pod":
		return stageResourceMatches(id, r.Observation.Archive.Pod.Name, namespace)
	case "transfer":
		return kubeName.MatchString(id.Name) && stageResourceMatches(id, id.Name, "velero")
	case "pv":
		return stageResourceMatches(id, "pvc-"+r.resource("claim").UID, "")
	case "volume":
		return stageResourceMatches(id, r.resource("pv").Name, rustFSReplayJournalNamespace)
	case "credential":
		return stageResourceMatches(id, rustFSReplaySecret, namespace)
	case "reader":
		return stageResourceMatches(id, rustFSReplayApp, namespace)
	}
	return false
}

func (r rustFSReplayRecord) manifest() (object, error) {
	if !r.valid() {
		return nil, errRustFSReplayScope
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": rustFSReplayNamespacePrefix + r.Run, "namespace": rustFSReplayJournalNamespace,
			"labels": object{rustFSReplayOwner: r.Run, "velero.io/exclude-from-backup": "true"}},
		"data": object{"record": string(raw)}}, nil
}

func rustFSReadReplayJournal(cm object, id benchmarkResource) (rustFSReplayRecord, error) {
	var zero, record rustFSReplayRecord
	raw := []byte(text(cm, "data", "record"))
	if !recoveredNativeObject(cm, "v1", "ConfigMap", rustFSReplayJournalNamespace) || benchmarkIdentity(cm) != id ||
		value(cm, "metadata", "ownerReferences") != nil || value(cm, "binaryData") != nil ||
		len(valueObject(cm, "data")) != 1 || strictjson.Validate(raw, nil) != nil ||
		json.Unmarshal(raw, &record) != nil || !record.valid() ||
		!stageResourceMatches(id, rustFSReplayNamespacePrefix+record.Run, rustFSReplayJournalNamespace) ||
		text(cm, "metadata", "labels", rustFSReplayOwner) != record.Run ||
		text(cm, "metadata", "labels", "velero.io/exclude-from-backup") != "true" {
		return zero, errRustFSReplayScope
	}
	for _, resource := range record.Resources {
		if resource.Identity.UID == id.UID {
			return zero, errRustFSReplayScope
		}
	}
	return record, nil
}

func createRustFSReplayJournal(ctx context.Context, c client, record rustFSReplayRecord) (rustFSReplayJournal, error) {
	var zero rustFSReplayJournal
	request, err := authorizeRustFSReplay(os.Getenv, rustFSReplayOperation)
	if c.context != "admin@prod" || !commandContextActive(ctx) || err != nil ||
		record.Run != os.Getenv("GITHUB_RUN_ID") || record.Source != os.Getenv("GITHUB_SHA") ||
		record.CutoverRun != request.CutoverRun || record.Confirmation != request.Confirmation ||
		len(record.Resources) != 0 || record.Pending != "" || record.Compared || record.Retiring || record.Retired {
		return zero, errRustFSReplayScope
	}
	desired, err := record.manifest()
	if err != nil {
		return zero, err
	}
	name := text(desired, "metadata", "name")
	current, err := c.get(ctx, "configmap", rustFSReplayJournalNamespace, name, true)
	if err != nil || current != nil {
		return zero, errRustFSReplayScope
	}
	created, err := c.create(ctx, record.Source, desired)
	if err != nil {
		return zero, err
	}
	journal := rustFSReplayJournal{identity: benchmarkIdentity(created), record: record}
	_, err = journal.readback(ctx, c)
	return journal, err
}

func (j rustFSReplayJournal) readback(ctx context.Context, c client) (object, error) {
	current, err := c.get(ctx, "configmap", j.identity.Namespace, j.identity.Name, false)
	if err != nil {
		return nil, err
	}
	record, err := rustFSReadReplayJournal(current, j.identity)
	if err != nil || !reflect.DeepEqual(record, j.record) {
		return nil, errRustFSReplayScope
	}
	return current, nil
}

func (j *rustFSReplayJournal) reserve(ctx context.Context, c client, role string) error {
	if role == "" || j.record.Pending != "" {
		return errRustFSReplayScope
	}
	next := j.record
	next.Pending = role
	return j.save(ctx, c, next)
}

func (j *rustFSReplayJournal) add(ctx context.Context, c client, role string, id benchmarkResource) error {
	if rustFSReplayCreates(role) && j.record.Pending != role ||
		!rustFSReplayCreates(role) && j.record.Pending != "" || id.UID == j.identity.UID {
		return errRustFSReplayScope
	}
	next := j.record
	next.Resources = append(slices.Clone(j.record.Resources), rustFSReplayResource{Role: role, Identity: id})
	next.Pending = ""
	return j.save(ctx, c, next)
}

func (j *rustFSReplayJournal) save(ctx context.Context, c client, next rustFSReplayRecord) error {
	return j.saveFrom(ctx, c, j.record.Source, next)
}

func (j *rustFSReplayJournal) saveFrom(ctx context.Context, c client, currentSource string, next rustFSReplayRecord) error {
	if c.context != "admin@prod" || !commandContextActive(ctx) ||
		next.Run != j.record.Run || next.Source != j.record.Source ||
		next.CutoverRun != j.record.CutoverRun || next.Confirmation != j.record.Confirmation ||
		next.Observation != j.record.Observation || next.Executor != j.record.Executor ||
		next.HelperDigest != j.record.HelperDigest || !next.valid() ||
		len(next.Resources) < len(j.record.Resources) ||
		!slices.Equal(next.Resources[:len(j.record.Resources)], j.record.Resources) ||
		j.record.Compared && !next.Compared || j.record.Retiring && !next.Retiring || j.record.Retired && !next.Retired {
		return errRustFSReplayScope
	}
	before, err := j.readback(ctx, c)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(next)
	if err != nil || sourceCurrent(ctx, c.run, currentSource) != nil {
		return errRustFSReplayScope
	}
	if err := c.patch(ctx, "configmap", j.identity.Namespace, before, object{
		"op": "replace", "path": "/data/record", "value": string(raw),
	}); err != nil {
		return err
	}
	after := rustFSReplayJournal{identity: j.identity, record: next}
	if _, err := after.readback(ctx, c); err != nil {
		return err
	}
	*j = after
	return nil
}
