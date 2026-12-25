package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"
)

const cnpgStreamingRecoveryFenceDenial = "The database streaming recovery claims are reserved for the verified copy and replay Pods"

func cnpgStreamingRecoveryFence(record cnpgStreamingRecoveryRecord, assets cnpgStreamingRecoveryAssets, executor string) (object, error) {
	namespace := record.Cluster.Namespace
	databaseMatchesNamespace := namespace == "ate-system" && record.Database == "substrate-db" ||
		namespace == "kagent" && record.Database == "kagent-db"
	if !validBenchmarkOwner(record.Run, record.Source) || !validCorootKeeperFenceUser(executor) || !databaseMatchesNamespace {
		return nil, errors.New("the streaming recovery fence needs its exact workflow actor and namespace")
	}
	backupName, replayName := text(assets.BackupClaim, "metadata", "name"), text(assets.ReplayClaim, "metadata", "name")
	copyName, proofName := text(assets.CopyPod, "metadata", "name"), text(assets.ReplayPod, "metadata", "name")
	if !kubeName.MatchString(backupName) || !kubeName.MatchString(replayName) || !kubeName.MatchString(copyName) || !kubeName.MatchString(proofName) {
		return nil, errCNPGStreamingRecoveryAssets
	}
	nameEquals := func(name string) string { return "object.metadata.name == " + strconv.Quote(name) }
	claimEquals := func(name string) string {
		return "has(v.persistentVolumeClaim) && v.persistentVolumeClaim.claimName == " + strconv.Quote(name)
	}
	backup, replay := claimEquals(backupName), claimEquals(replayName)
	label := strconv.Quote(cnpgStreamingRunLabel)
	affected := "(" + nameEquals(copyName) + ") || (" + nameEquals(proofName) + ") || " +
		"(has(object.metadata.labels) && " + label + " in object.metadata.labels && object.metadata.labels[" + label + "] == " + strconv.Quote(record.Run) + ") || " +
		"(has(object.spec.volumes) && object.spec.volumes.exists(v, (" + backup + ") || (" + replay + ")))"
	owner := strconv.Quote(cnpgStreamingRecoveryOwner)
	caller := "request.userInfo.username == " + strconv.Quote(executor) +
		" && has(object.metadata.annotations) && " + owner + " in object.metadata.annotations && object.metadata.annotations[" + owner +
		"] == " + strconv.Quote(record.Run+":"+record.Source) +
		" && has(object.spec.automountServiceAccountToken) && !object.spec.automountServiceAccountToken" +
		" && (!has(object.spec.hostNetwork) || !object.spec.hostNetwork)" +
		" && (!has(object.spec.hostPID) || !object.spec.hostPID) && (!has(object.spec.hostIPC) || !object.spec.hostIPC)" +
		" && (!has(object.spec.initContainers) || size(object.spec.initContainers) == 0)" +
		" && (!has(object.spec.ephemeralContainers) || size(object.spec.ephemeralContainers) == 0)" +
		" && has(object.spec.volumes) && size(object.spec.containers) == 1" +
		" && !has(object.spec.containers[0].args) && !has(object.spec.containers[0].env) && !has(object.spec.containers[0].envFrom)" +
		" && !has(object.spec.containers[0].lifecycle)"
	commandMatches := func(pod object) (string, error) {
		containers, _ := value(pod, "spec", "containers").([]any)
		if len(containers) != 1 {
			return "", errCNPGStreamingRecoveryAssets
		}
		container := containers[0].(object)
		command, _ := value(container, "command").([]any)
		quoted := make([]string, 0, len(command))
		for _, raw := range command {
			arg, ok := raw.(string)
			if !ok {
				return "", errCNPGStreamingRecoveryAssets
			}
			quoted = append(quoted, strconv.Quote(arg))
		}
		image := text(container, "image")
		if len(quoted) < 6 || !recoveryDigest.MatchString(image) {
			return "", errCNPGStreamingRecoveryAssets
		}
		return "object.spec.containers[0].image == " + strconv.Quote(image) +
			" && object.spec.containers[0].command == [" + strings.Join(quoted, ",") + "]", nil
	}
	copyCommand, err := commandMatches(assets.CopyPod)
	if err != nil {
		return nil, err
	}
	replayCommand, err := commandMatches(assets.ReplayPod)
	if err != nil {
		return nil, err
	}
	copyAdmission := nameEquals(copyName) + " && " + copyCommand +
		" && size(object.spec.volumes) == 5 && object.spec.volumes.exists_one(v, " + backup + ") && !object.spec.volumes.exists(v, " + replay + ")"
	proof := nameEquals(proofName) + " && " + replayCommand +
		" && size(object.spec.volumes) == 4 && object.spec.volumes.exists_one(v, " + backup + " && has(v.persistentVolumeClaim.readOnly) && v.persistentVolumeClaim.readOnly)" +
		" && object.spec.volumes.exists_one(v, " + replay + ") && !object.spec.volumes.exists(v, has(v.secret) || has(v.projected))"
	ownerValue := record.Run + ":" + record.Source
	fence := corootKeeperAdmissionFence("lh-cnpg-stream-pod-"+record.Run, ownerValue, "pods",
		"!("+affected+") || (("+caller+") && (("+copyAdmission+") || ("+proof+")))", cnpgStreamingRecoveryFenceDenial)
	valueObject(fence, "metadata")["annotations"] = object{cnpgStreamingRecoveryOwner: ownerValue}
	spec := valueObject(fence, "spec")
	spec["matchConditions"] = []any{object{"name": "database-stream-source-namespace", "expression": "request.namespace == " + strconv.Quote(namespace)}}
	rule := valueObject(spec, "matchConstraints")["resourceRules"].([]any)[0].(object)
	rule["operations"] = []any{"CREATE", "UPDATE"}
	rule["resources"] = []any{"pods", "pods/ephemeralcontainers"}
	return fence, nil
}

func proveCNPGStreamingRecoveryFence(ctx context.Context, c client, record cnpgStreamingRecoveryRecord,
	assets cnpgStreamingRecoveryAssets, candidate, policy object, receipt benchmarkFenceReceipt, roster []benchmarkAPIServer,
) (benchmarkAdmissionEpoch, error) {
	var epoch benchmarkAdmissionEpoch
	var latest error
	err := waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		next, probeErr := proveReferenceFenceForRoster(ctx, c, record.Source, "", policy, receipt, roster,
			func(ctx context.Context, client *http.Client, endpoint *url.URL) error {
				return probeCNPGStreamingRecoveryFence(ctx, client, endpoint, record.Cluster.Namespace, assets, candidate, policy)
			})
		if ctx.Err() == nil {
			epoch, latest = next, probeErr
		}
		return probeErr
	})
	return epoch, errors.Join(err, latest)
}

func probeCNPGStreamingRecoveryFence(ctx context.Context, c *http.Client, endpoint *url.URL, namespace string,
	assets cnpgStreamingRecoveryAssets, candidate, policy object,
) error {
	const probeName = "cnpg-stream-admission-probe"
	path := "/api/v1/namespaces/" + namespace + "/pods"
	policyName := text(policy, "metadata", "name")
	for _, claim := range []object{assets.BackupClaim, assets.ReplayClaim} {
		probe := keeperPodProbe(text(claim, "metadata", "name"))
		metadata := valueObject(probe, "metadata")
		metadata["name"], metadata["namespace"] = probeName, namespace
		status, raw, err := benchmarkAdmissionRequest(ctx, c, endpoint, path, http.MethodPost, "application/json", probe)
		if err != nil || !benchmarkDenialMatches(status, raw, "", "pods", probeName, policyName, policyName, cnpgStreamingRecoveryFenceDenial) {
			return fmt.Errorf("the serving API did not prove the streaming recovery claim fence (HTTP %d)", status)
		}
	}
	status, raw, err := benchmarkAdmissionRequest(ctx, c, endpoint, path, http.MethodPost, "application/json", candidate)
	var admitted object
	if err != nil || status != http.StatusCreated || json.Unmarshal(raw, &admitted) != nil {
		return fmt.Errorf("the serving API did not admit the streaming recovery Pod (HTTP %d)", status)
	}
	if mismatch := storageCopyVolumePodShapeMismatch(admitted, candidate, namespace, cnpgStreamingRecoveryOwner); mismatch != "" {
		return fmt.Errorf("the admitted streaming recovery Pod changed %s", mismatch)
	}
	if !matchesCNPGStreamingRecoveryPod(admitted, candidate, namespace) {
		return errors.New("the admitted streaming recovery Pod changed its placement or DNS isolation")
	}
	return nil
}

func matchesCNPGStreamingRecoveryPod(observed, expected object, namespace string) bool {
	return storageCopyVolumePodShapeMismatch(observed, expected, namespace, cnpgStreamingRecoveryOwner) == "" &&
		reflect.DeepEqual(value(observed, "spec", "nodeSelector"), value(expected, "spec", "nodeSelector")) &&
		reflect.DeepEqual(value(observed, "spec", "dnsConfig"), value(expected, "spec", "dnsConfig")) &&
		text(observed, "spec", "dnsPolicy") == "None"
}
