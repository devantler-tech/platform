package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	corootApplicationTemplateJournal = "longhorn-v2-coroot-app-template"
	corootApplicationControllerPath  = "/apis/apps/v1/namespaces/" + corootApplicationNamespace + "/statefulsets/" + corootApplication
	observeCorootApplicationTemplate = "observe-coroot-application-v2-template"
	adoptCorootApplicationTemplate   = "adopt-coroot-application-v2-template"
)

type corootApplicationTemplateAdoption struct {
	Run, Source string
	Before      corootApplicationTemplateWitness
}

func dispatchCorootApplicationTemplate(ctx context.Context, c client, getenv func(string) string) (string, error) {
	operation, confirm, token := getenv("LONGHORN_V2_OPERATION"), getenv("LONGHORN_V2_CONFIRM"), getenv("HCLOUD_TOKEN")
	if token == "" || getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return "", errCorootApplicationTemplate
	}
	var digest string
	switch operation {
	case observeCorootApplicationTemplate:
		if confirm != operation {
			return "", errCorootApplicationTemplate
		}
		c.run = corootApplicationCutoverReadCommand
	case adoptCorootApplicationTemplate:
		var found bool
		digest, found = strings.CutPrefix(confirm, operation+":")
		if !found || !retentionDigest.MatchString(digest) {
			return "", errCorootApplicationTemplate
		}
	default:
		return "", errCorootApplicationTemplate
	}
	if err := authorizeWorkflow(getenv, confirm); err != nil {
		return "", err
	}
	c.readProviderVolume = func(ctx context.Context, handle string) (object, error) {
		return readOpenBaoProviderVolume(ctx, nil, token, handle)
	}
	return runCorootApplicationTemplateAdoption(ctx, c, getenv("GITHUB_SHA"), getenv("GITHUB_RUN_ID"), digest)
}

func (w corootApplicationTemplateWitness) eligible() bool {
	if w.Class != "hcloud" || w.SpecSHA == w.TargetSHA || !kubeName.MatchString(w.Revision) ||
		!retentionDigest.MatchString(w.SpecSHA) || !retentionDigest.MatchString(w.TargetSHA) || !retentionDigest.MatchString(w.CorootSHA) {
		return false
	}
	identities := map[string]bool{}
	record := func(r benchmarkResource, name, namespace string) bool {
		if !stageResourceMatches(r, name, namespace) || identities[r.UID] {
			return false
		}
		identities[r.UID] = true
		return true
	}
	if !record(w.Controller, corootApplication, corootApplicationNamespace) || !record(w.Budget, corootApplication, corootApplicationNamespace) ||
		!record(w.Service, corootApplication, corootApplicationNamespace) || !record(w.Operator, "coroot-operator", corootApplicationNamespace) ||
		!record(w.Coroot, "coroot", corootApplicationNamespace) {
		return false
	}
	for i, m := range w.Members {
		name := corootApplication + "-" + strconv.Itoa(i)
		if !record(m.Pod, name, corootApplicationNamespace) || !record(m.Claim, "data-"+name, corootApplicationNamespace) ||
			!benchmarkDynamicVolume.MatchString(m.PV.Name) || !record(m.PV, m.PV.Name, "") || !record(m.Volume, m.PV.Name, "longhorn-system") ||
			!postgresContainerID.MatchString(m.Process.Container) {
			return false
		}
		if _, err := time.Parse(time.RFC3339Nano, m.Process.StartedAt); err != nil {
			return false
		}
	}
	return true
}

func runCorootApplicationTemplateAdoption(ctx context.Context, c client, source, run, confirmation string) (string, error) {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || (confirmation != "" && !retentionDigest.MatchString(confirmation)) {
		return "", errCorootApplicationTemplate
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return "", err
	}
	record, checkpoint, err := readCorootApplicationTemplateAdoption(ctx, c)
	if err != nil {
		return "", err
	}
	if checkpoint != nil && record.Run == run {
		return "", errCorootApplicationTemplate
	}
	sourceSet, err := c.get(ctx, "statefulset", corootApplicationNamespace, corootApplication, true)
	if err != nil {
		return "", err
	}
	if sourceSet == nil && checkpoint != nil {
		if confirmation == "" {
			digest, err := keeperTemplateSHA(corootApplicationTemplateAdoption{Source: source, Before: record.Before})
			if err != nil {
				return "", err
			}
			if err := authorizeCorootApplicationTemplateContinuation(ctx, c, source, digest, record); err != nil {
				return "", err
			}
			return fmt.Sprintf("COROOT_APPLICATION_TEMPLATE=OBSERVED digest=%s writes=0", digest), nil
		}
		if err := authorizeCorootApplicationTemplateContinuation(ctx, c, source, confirmation, record); err != nil {
			return "", err
		}
		return verifyApplicationTemplateAdoption(ctx, c, source, record.Before, storage.Disks, nil)
	}
	live, controller, err := readCorootApplicationTemplateWitness(ctx, c, source, storage.Disks)
	if err != nil {
		return "", err
	}
	if live.Class == "longhorn-v2" {
		if checkpoint == nil || !corootApplicationTemplateAdopted(record.Before, live) {
			return "", errCorootApplicationTemplate
		}
		return "COROOT_APPLICATION_TEMPLATE=VERIFIED class=longhorn-v2 members=2 claims=2", nil
	}
	if !live.eligible() || checkpoint != nil && record.Before != live {
		return "", errCorootApplicationTemplate
	}
	digest, err := keeperTemplateSHA(corootApplicationTemplateAdoption{Source: source, Before: live})
	if err != nil {
		return "", err
	}
	if confirmation == "" {
		return fmt.Sprintf("COROOT_APPLICATION_TEMPLATE=OBSERVED digest=%s writes=0", digest), nil
	}
	if confirmation != digest {
		return "", errCorootApplicationTemplate
	}
	if checkpoint != nil {
		if err := authorizeCorootApplicationTemplateContinuation(ctx, c, source, confirmation, record); err != nil {
			return "", err
		}
	}
	if err := c.deleteObservedWithOptions(ctx, source, corootApplicationControllerPath, controller, "Orphan", true); err != nil {
		return "", err
	}
	if checkpoint == nil {
		record = corootApplicationTemplateAdoption{Run: run, Source: source, Before: live}
		checkpoint, err = createCorootApplicationTemplateAdoption(ctx, c, record)
		if err != nil {
			return "", err
		}
	}
	latest, controller, err := readCorootApplicationTemplateWitness(ctx, c, source, storage.Disks)
	if err != nil || latest != record.Before {
		return "", errors.Join(err, errCorootApplicationTemplate)
	}
	stored, native, err := readCorootApplicationTemplateAdoption(ctx, c)
	if err != nil || stored != record || benchmarkIdentity(native) != benchmarkIdentity(checkpoint) {
		return "", errors.Join(err, errCorootApplicationTemplate)
	}
	requestErr := c.deleteObservedWithPropagation(ctx, source, corootApplicationControllerPath, controller, "Orphan")
	return verifyApplicationTemplateAdoption(ctx, c, source, record.Before, storage.Disks, requestErr)
}

func verifyApplicationTemplateAdoption(ctx context.Context, c client, source string, before corootApplicationTemplateWitness,
	disks []cnpgRecoveryDiskBinding, requestErr error) (string, error) {
	err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		after, _, err := readCorootApplicationTemplateWitness(ctx, c, source, disks)
		if err != nil || !corootApplicationTemplateAdopted(before, after) {
			return errors.Join(err, errCorootApplicationTemplate)
		}
		return nil
	})
	if err != nil {
		return "", errors.Join(requestErr, err)
	}
	return "COROOT_APPLICATION_TEMPLATE=ADOPTED class=longhorn-v2 originalProcesses=2 originalClaims=2", nil
}

func authorizeCorootApplicationTemplateContinuation(ctx context.Context, c client, source, confirmation string, record corootApplicationTemplateAdoption) error {
	digest, err := keeperTemplateSHA(corootApplicationTemplateAdoption{Source: source, Before: record.Before})
	if err != nil || digest != confirmation {
		return errors.Join(err, errCorootApplicationTemplate)
	}
	previous, err := readFinishedMigrationRun(ctx, c, record.Run, record.Source)
	if err != nil || previous.Attempt != 1 || previous.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" ||
		(previous.Conclusion != "failure" && previous.Conclusion != "cancelled" && previous.Conclusion != "timed_out") {
		return errors.Join(err, errCorootApplicationTemplate)
	}
	return nil
}

func readCorootApplicationTemplateAdoption(ctx context.Context, c client) (corootApplicationTemplateAdoption, object, error) {
	var zero, record corootApplicationTemplateAdoption
	cm, err := c.get(ctx, "configmap", "longhorn-system", corootApplicationTemplateJournal, true)
	if err != nil || cm == nil {
		return zero, nil, err
	}
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") || value(cm, "immutable") != true ||
		text(cm, "metadata", "name") != corootApplicationTemplateJournal || len(valueObject(cm, "data")) != 1 ||
		value(cm, "metadata", "ownerReferences") != nil || len(raw) > 16<<10 || json.Unmarshal([]byte(raw), &record) != nil || !record.Before.eligible() ||
		!validBenchmarkOwner(record.Run, record.Source) || text(cm, "metadata", "annotations", corootApplicationCopyOwner) != record.Run+":"+record.Source {
		return zero, nil, errCorootApplicationTemplate
	}
	canonical, err := json.Marshal(record)
	if err != nil || string(canonical) != raw {
		return zero, nil, errors.Join(err, errCorootApplicationTemplate)
	}
	return record, cm, nil
}

func createCorootApplicationTemplateAdoption(ctx context.Context, c client, record corootApplicationTemplateAdoption) (object, error) {
	if !validBenchmarkOwner(record.Run, record.Source) || !record.Before.eligible() {
		return nil, errCorootApplicationTemplate
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	return c.create(ctx, record.Source, object{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
		"metadata": object{"name": corootApplicationTemplateJournal, "namespace": "longhorn-system",
			"annotations": object{corootApplicationCopyOwner: record.Run + ":" + record.Source}},
		"data": object{"record": string(raw)}})
}
