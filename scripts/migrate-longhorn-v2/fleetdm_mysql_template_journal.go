package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

const fleetDMTemplateAdoptionJournalName = "longhorn-v2-fleetdm-template-adoption"

type fleetDMTemplateAdoptionRecord struct {
	Run, Source, AttemptRun, AttemptSource string
	CutoverRun, CutoverSource              string
	Phase, MySQLIdentity                   string
	Serving                                fleetDMServingV2
	Release, Claim, PV, Volume, Revision   benchmarkResource
	Replacement                            benchmarkResource `json:",omitzero"`
	ControllerJSON, StrategyJSON           string
	ExplicitHelmSuspend                    bool
}

func (r fleetDMTemplateAdoptionRecord) valid() bool {
	if !validBenchmarkOwner(r.Run, r.Source) || !validBenchmarkOwner(r.AttemptRun, r.AttemptSource) ||
		!validBenchmarkOwner(r.CutoverRun, r.CutoverSource) || r.Run == r.CutoverRun || r.AttemptRun == r.CutoverRun ||
		r.Run == r.AttemptRun && r.Source != r.AttemptSource ||
		!retentionDigest.MatchString(r.MySQLIdentity) ||
		!stageResourceMatches(r.Serving.Controller, fleetDMMySQLController, fleetDMNamespace) ||
		!stageResourceMatches(r.Serving.Pod, fleetDMMySQLPod, fleetDMNamespace) ||
		!kubeName.MatchString(r.Serving.Node) || !postgresContainerID.MatchString(r.Serving.Process) ||
		!stageResourceMatches(r.Release, fleetDMNamespace, fleetDMNamespace) ||
		!stageResourceMatches(r.Claim, fleetDMMySQLClaim, fleetDMNamespace) ||
		!kubeName.MatchString(r.Serving.Revision) || !stageResourceMatches(r.Revision, r.Serving.Revision, fleetDMNamespace) ||
		!kubeName.MatchString(r.PV.Name) ||
		!stageResourceMatches(r.PV, r.PV.Name, "") ||
		!stageResourceMatches(r.Volume, r.PV.Name, fleetDMCutoverJournalNamespace) {
		return false
	}
	if _, err := time.Parse(time.RFC3339Nano, r.Serving.StartedAt); err != nil {
		return false
	}
	if _, _, err := r.objects(); err != nil {
		return false
	}
	switch r.Phase {
	case "prepared", "pause-requested", "orphan-requested", "recreate-requested":
		return r.Replacement == (benchmarkResource{})
	case "controller-created", "rollout-resume-requested", "rolling-restored", "helm-resume-requested", "template-active":
		return stageResourceMatches(r.Replacement, fleetDMMySQLController, fleetDMNamespace) &&
			r.Replacement.UID != r.Serving.Controller.UID
	default:
		return false
	}
}

func (r fleetDMTemplateAdoptionRecord) objects() (object, object, error) {
	var controller, strategy object
	if len(r.ControllerJSON) > 64<<10 || len(r.StrategyJSON) > 4<<10 ||
		decodeIsolationJSON([]byte(r.ControllerJSON), &controller) != nil ||
		decodeIsolationJSON([]byte(r.StrategyJSON), &strategy) != nil ||
		len(controller) != 4 || text(controller, "apiVersion") != "apps/v1" || text(controller, "kind") != "StatefulSet" ||
		text(controller, "metadata", "name") != fleetDMMySQLController || text(controller, "metadata", "namespace") != fleetDMNamespace ||
		len(valueObject(controller, "metadata")) != 4 ||
		text(controller, "metadata", "annotations", fleetDMTemplateAdoptionOwner) != r.Run+":"+r.Source ||
		text(controller, "metadata", "annotations", "meta.helm.sh/release-name") != fleetDMNamespace ||
		text(controller, "metadata", "annotations", "meta.helm.sh/release-namespace") != fleetDMNamespace ||
		text(controller, "metadata", "labels", "app.kubernetes.io/managed-by") != "Helm" ||
		value(controller, "spec", "replicas") != float64(1) ||
		text(controller, "spec", "updateStrategy", "type") != "OnDelete" ||
		text(controller, "spec", "persistentVolumeClaimRetentionPolicy", "whenDeleted") != "Retain" ||
		text(controller, "spec", "persistentVolumeClaimRetentionPolicy", "whenScaled") != "Retain" ||
		text(strategy, "type") != "RollingUpdate" {
		return nil, nil, errFleetDMTemplateAdoption
	}
	templates, _ := value(controller, "spec", "volumeClaimTemplates").([]any)
	if len(templates) != 1 {
		return nil, nil, errFleetDMTemplateAdoption
	}
	claim, _ := templates[0].(object)
	if text(claim, "metadata", "name") != "data" || text(claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(claim, "spec", "resources", "requests", "storage") != fleetDMMySQLSize {
		return nil, nil, errFleetDMTemplateAdoption
	}
	tag, digest, _ := r.Serving.mysqlArtifact()
	if digest == "" || tag != "" && !fleetDMMySQLDeclarationMatches(valueObject(controller, "spec", "template"), tag) {
		return nil, nil, errFleetDMTemplateAdoption
	}
	return controller, strategy, nil
}

func (r fleetDMTemplateAdoptionRecord) object() (object, error) {
	if !r.valid() {
		return nil, errFleetDMTemplateAdoption
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": fleetDMTemplateAdoptionJournalName, "namespace": fleetDMCutoverJournalNamespace,
			"annotations": object{fleetDMTemplateAdoptionOwner: r.Run + ":" + r.Source}},
		"data": object{"record": string(raw)}}, nil
}

func readFleetDMTemplateAdoptionRecord(cm object) (fleetDMTemplateAdoptionRecord, error) {
	var record fleetDMTemplateAdoptionRecord
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", fleetDMCutoverJournalNamespace) ||
		text(cm, "metadata", "name") != fleetDMTemplateAdoptionJournalName || len(valueObject(cm, "data")) != 1 ||
		len(raw) > 160<<10 || json.Unmarshal([]byte(raw), &record) != nil || !record.valid() ||
		text(cm, "metadata", "annotations", fleetDMTemplateAdoptionOwner) != record.Run+":"+record.Source {
		return fleetDMTemplateAdoptionRecord{}, errFleetDMTemplateAdoption
	}
	canonical, err := json.Marshal(record)
	if err != nil || string(canonical) != raw {
		return fleetDMTemplateAdoptionRecord{}, errFleetDMTemplateAdoption
	}
	return record, nil
}

func (r fleetDMTemplateAdoptionRecord) accepts(next fleetDMTemplateAdoptionRecord) bool {
	if !next.valid() {
		return false
	}
	if r.AttemptRun != next.AttemptRun {
		r.AttemptRun, r.AttemptSource = next.AttemptRun, next.AttemptSource
		return r == next
	}
	switch r.Phase {
	case "prepared":
		r.Phase = "pause-requested"
	case "pause-requested":
		r.Phase = "orphan-requested"
	case "orphan-requested":
		r.Phase = "recreate-requested"
	case "recreate-requested":
		r.Phase, r.Replacement = "controller-created", next.Replacement
	case "controller-created":
		r.Phase = "rollout-resume-requested"
	case "rollout-resume-requested":
		r.Phase = "rolling-restored"
	case "rolling-restored":
		r.Phase = "helm-resume-requested"
	case "helm-resume-requested":
		r.Phase = "template-active"
	default:
		return false
	}
	return r == next
}

func (c client) confirmFleetDMTemplateCheckpoint(ctx context.Context, next fleetDMTemplateAdoptionRecord,
	previous benchmarkResource, writeErr error,
) error {
	current, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMTemplateAdoptionJournalName, false)
	actual, decodeErr := readFleetDMTemplateAdoptionRecord(current)
	if err != nil || decodeErr != nil || actual != next ||
		previous != (benchmarkResource{}) && benchmarkIdentity(current) != previous {
		return errors.Join(err, decodeErr, writeErr, errFleetDMTemplateAdoption)
	}
	return nil
}

func (c client) advanceFleetDMTemplateAdoption(ctx context.Context, cm object, next fleetDMTemplateAdoptionRecord) error {
	prior, err := readFleetDMTemplateAdoptionRecord(cm)
	if err != nil || c.context != "admin@prod" || !prior.accepts(next) {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	if err := sourceCurrent(ctx, c.run, next.AttemptSource); err != nil {
		return err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	writeErr := c.patch(ctx, "configmap", fleetDMCutoverJournalNamespace, cm,
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(raw)})
	return c.confirmFleetDMTemplateCheckpoint(ctx, next, benchmarkIdentity(cm), writeErr)
}
