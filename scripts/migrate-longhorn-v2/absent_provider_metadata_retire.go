package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const absentMetadataOwner = "storage.platform.devantler.tech/absent-provider-metadata-owner"

type absentProviderMetadataReceipt struct {
	Target, Run, Source string
	Binding             absentProviderMetadataBinding
}

func absentProviderMetadataDigest(target, source string, binding absentProviderMetadataBinding) string {
	raw, _ := json.Marshal(absentProviderMetadataReceipt{Target: target, Source: source, Binding: binding})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func absentProviderMetadataGone(g absentProviderMetadataGraph, binding absentProviderMetadataBinding) bool {
	if g.claim != nil {
		return false
	}
	for _, pv := range g.pvs {
		if text(pv, "metadata", "name") == binding.PV.Name ||
			text(pv, "spec", "csi", "driver") == "csi.hetzner.cloud" && text(pv, "spec", "csi", "volumeHandle") == binding.Handle ||
			text(pv, "spec", "claimRef", "namespace") == binding.Claim.Namespace && text(pv, "spec", "claimRef", "name") == binding.Claim.Name {
			return false
		}
	}
	for _, spec := range g.podSpecs {
		if podReferencesClaim(object{"spec": spec}, binding.Claim.Name) {
			return false
		}
	}
	for _, attachment := range g.attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == binding.PV.Name {
			return false
		}
	}
	return true
}

func readAbsentProviderMetadataReceipt(ctx context.Context, c client, target string) (absentProviderMetadataReceipt, object, error) {
	var zero absentProviderMetadataReceipt
	name := "longhorn-v2-absent-provider-metadata-" + target
	cm, err := c.get(ctx, "configmap", "longhorn-system", name, true)
	if err != nil || cm == nil {
		return zero, nil, err
	}
	var receipt absentProviderMetadataReceipt
	raw := []byte(text(cm, "data", "record"))
	namespace, claim := absentProviderMetadataTarget(target)
	if namespace == "" || !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") ||
		value(cm, "immutable") != true || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &receipt) != nil ||
		receipt.Target != target || !validBenchmarkOwner(receipt.Run, receipt.Source) ||
		text(cm, "metadata", "annotations", absentMetadataOwner) != receipt.Run+":"+receipt.Source ||
		receipt.Binding.Claim.Name != claim || receipt.Binding.Claim.Namespace != namespace ||
		!isolationUID.MatchString(receipt.Binding.Claim.UID) || !isolationUID.MatchString(receipt.Binding.PV.UID) ||
		!kubeName.MatchString(receipt.Binding.PV.Name) || receipt.Binding.PV.Namespace != "" {
		return zero, nil, errAbsentProviderMetadata
	}
	if _, ok := parseProviderVolumeHandle(receipt.Binding.Handle); !ok {
		return zero, nil, errAbsentProviderMetadata
	}
	return receipt, cm, nil
}

func recordAbsentProviderMetadata(ctx context.Context, c client, receipt absentProviderMetadataReceipt) (object, error) {
	raw, err := json.Marshal(receipt)
	if err != nil {
		return nil, err
	}
	created, err := c.create(ctx, receipt.Source, object{
		"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
		"metadata": object{"name": "longhorn-v2-absent-provider-metadata-" + receipt.Target, "namespace": "longhorn-system",
			"annotations": object{absentMetadataOwner: receipt.Run + ":" + receipt.Source}},
		"data": object{"record": string(raw)},
	})
	if err != nil {
		return nil, err
	}
	saved, cm, err := readAbsentProviderMetadataReceipt(ctx, c, receipt.Target)
	if err != nil || saved != receipt || benchmarkIdentity(cm) != benchmarkIdentity(created) {
		return nil, errAbsentProviderMetadata
	}
	return cm, nil
}

func retireAbsentProviderMetadata(ctx context.Context, c client, transport http.RoundTripper, token, source, run, target, confirmation string) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || sourceCurrent(ctx, c.run, source) != nil {
		return errAbsentProviderMetadata
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	receipt, cm, err := readAbsentProviderMetadataReceipt(ctx, c, target)
	if err != nil {
		return err
	}
	if cm != nil {
		previous, err := readFinishedMigrationRun(ctx, c, receipt.Run, receipt.Source)
		if err != nil || previous.Attempt != 1 || receipt.Run == run || previous.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
			return errAbsentProviderMetadata
		}
		g, err := readAbsentProviderMetadataGraph(ctx, c, target)
		if err != nil {
			return err
		}
		if absentProviderMetadataGone(g, receipt.Binding) {
			if confirmation != absentProviderMetadataDigest(target, source, receipt.Binding) {
				return errAbsentProviderMetadata
			}
			return verifyAbsentProviderMetadataGone(ctx, c, transport, token, source, receipt, cm)
		}
	}
	binding, err := observeAbsentProviderMetadata(ctx, c, transport, token, source, target)
	if err != nil || confirmation != absentProviderMetadataDigest(target, source, binding) {
		return errAbsentProviderMetadata
	}
	if cm == nil {
		receipt = absentProviderMetadataReceipt{Target: target, Run: run, Source: source, Binding: binding}
		cm, err = recordAbsentProviderMetadata(ctx, c, receipt)
		if err != nil {
			return err
		}
	} else if receipt.Binding != binding {
		return errAbsentProviderMetadata
	}
	if err := removeAbsentProviderMetadata(ctx, c, transport, token, source, receipt, cm); err != nil {
		return err
	}
	return verifyAbsentProviderMetadataGone(ctx, c, transport, token, source, receipt, cm)
}

func removeAbsentProviderMetadata(ctx context.Context, c client, transport http.RoundTripper, token, source string,
	receipt absentProviderMetadataReceipt, checkpoint object) error {
	graph, err := readAbsentProviderMetadataGraph(ctx, c, receipt.Target)
	if err != nil {
		return err
	}
	if graph.claim != nil {
		path := "/api/v1/namespaces/" + receipt.Binding.Claim.Namespace + "/persistentvolumeclaims/" + receipt.Binding.Claim.Name
		if err := deleteAbsentProviderRecord(ctx, c, transport, token, source, receipt, checkpoint, graph, path, true); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		var err error
		graph, err = readAbsentProviderMetadataGraph(ctx, c, receipt.Target)
		current, _, bindErr := bindAbsentProviderMetadata(receipt.Target, graph)
		if err != nil || bindErr != nil || current != receipt.Binding || graph.claim != nil {
			return errAbsentProviderMetadata
		}
		return nil
	}); err != nil {
		return err
	}
	path := "/api/v1/persistentvolumes/" + receipt.Binding.PV.Name
	return deleteAbsentProviderRecord(ctx, c, transport, token, source, receipt, checkpoint, graph, path, false)
}

func deleteAbsentProviderRecord(ctx context.Context, c client, transport http.RoundTripper, token, source string,
	receipt absentProviderMetadataReceipt, checkpoint object, graph absentProviderMetadataGraph, path string, claim bool) error {
	binding, pv, err := bindAbsentProviderMetadata(receipt.Target, graph)
	if err != nil || binding != receipt.Binding || claim != (graph.claim != nil) {
		return errAbsentProviderMetadata
	}
	record := pv
	if claim {
		record = graph.claim
	}
	if err := c.deleteObservedWithOptions(ctx, source, path, record, "Foreground", true); err != nil {
		return err
	}
	live, err := readAbsentProviderMetadataGraph(ctx, c, receipt.Target)
	if err != nil {
		return err
	}
	current, livePV, err := bindAbsentProviderMetadata(receipt.Target, live)
	if err != nil || current != binding || claim != (live.claim != nil) {
		return errAbsentProviderMetadata
	}
	latest := livePV
	if claim {
		latest = live.claim
	}
	if text(latest, "metadata", "resourceVersion") != text(record, "metadata", "resourceVersion") {
		return errAbsentProviderMetadata
	}
	if _, err := readOpenBaoProviderVolume(ctx, transport, token, binding.Handle); !errors.Is(err, errProviderVolumeNotFound) {
		return errAbsentProviderMetadata
	}
	saved, cm, err := readAbsentProviderMetadataReceipt(ctx, c, receipt.Target)
	if err != nil || saved != receipt || benchmarkIdentity(cm) != benchmarkIdentity(checkpoint) {
		return errAbsentProviderMetadata
	}
	return c.deleteObserved(ctx, source, path, record)
}

func verifyAbsentProviderMetadataGone(ctx context.Context, c client, transport http.RoundTripper, token, source string,
	receipt absentProviderMetadataReceipt, checkpoint object) error {
	return waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		graph, err := readAbsentProviderMetadataGraph(ctx, c, receipt.Target)
		if err != nil || !absentProviderMetadataGone(graph, receipt.Binding) {
			return errAbsentProviderMetadata
		}
		if _, err := readOpenBaoProviderVolume(ctx, transport, token, receipt.Binding.Handle); !errors.Is(err, errProviderVolumeNotFound) {
			return errAbsentProviderMetadata
		}
		saved, cm, err := readAbsentProviderMetadataReceipt(ctx, c, receipt.Target)
		if err != nil || saved != receipt || benchmarkIdentity(cm) != benchmarkIdentity(checkpoint) {
			return errAbsentProviderMetadata
		}
		return sourceCurrent(ctx, c.run, source)
	})
}
