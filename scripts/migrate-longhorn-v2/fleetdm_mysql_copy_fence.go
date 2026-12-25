package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
)

const fleetDMCopyFenceMessage = "The Fleet MySQL source and destination are temporarily reserved for the verified offline copy"

func fleetDMMySQLCopyFence(record fleetDMCutoverRecord, executor string) (object, error) {
	if !record.valid() || !validCorootKeeperFenceUser(executor) ||
		(record.Phase != "stop-verified" && record.Copy.Executor != executor) {
		return nil, errFleetDMCopyQuiescence
	}
	claim := func(name string) string {
		return "has(v.persistentVolumeClaim) && v.persistentVolumeClaim.claimName == " + strconv.Quote(name)
	}
	original, destination := claim(fleetDMMySQLClaim), claim(record.Witness.Stage.Claim.Name)
	owner := record.Run + ":" + record.Source
	protectOriginal := "has(v.persistentVolumeClaim.readOnly) && v.persistentVolumeClaim.readOnly"
	protectDestination := "!has(v.persistentVolumeClaim.readOnly) || !v.persistentVolumeClaim.readOnly"
	both := "has(object.spec.volumes) && object.spec.volumes.exists_one(v, " + original + ") && object.spec.volumes.exists_one(v, " + destination + ")"
	both += " && object.spec.volumes.all(v, !(" + original + ") || (" + protectOriginal + "))"
	both += " && object.spec.volumes.all(v, !(" + destination + ") || (" + protectDestination + "))"
	name := "has(object.metadata.name) && object.metadata.name == "
	copyOwner := "has(object.metadata.annotations) && " + strconv.Quote(fleetDMCopyOwner) +
		" in object.metadata.annotations && object.metadata.annotations[" + strconv.Quote(fleetDMCopyOwner) + "] == " + strconv.Quote(owner)
	approved := "(" + name + strconv.Quote(fleetDMCopyPodStem+record.Run) + ") && request.userInfo.username == " + strconv.Quote(executor) +
		" && (" + copyOwner + ") && (" + both + ")"
	blocked := "(" + name + strconv.Quote(fleetDMMySQLPod) + ") || (has(object.spec.volumes) && object.spec.volumes.exists(v, (" + original + ") || (" + destination + ")))"
	policy := corootKeeperAdmissionFence("lh-fleetdm-copy-"+record.Run, owner, "pods", "!("+blocked+") || ("+approved+")", fleetDMCopyFenceMessage)
	return fleetDMNamespaceFence(policy, owner), nil
}

func fleetDMNamespaceFence(policy object, owner string) object {
	valueObject(policy, "metadata")["annotations"] = object{fleetDMCopyOwner: owner}
	valueObject(policy, "spec")["matchConditions"] = []any{
		object{"name": "fleetdm-namespace", "expression": "request.namespace == " + strconv.Quote(fleetDMNamespace)},
	}
	return policy
}

func proveFleetDMCopyFence(ctx context.Context, c client, record fleetDMCutoverRecord, policy object,
	receipt benchmarkFenceReceipt, roster []benchmarkAPIServer,
) (benchmarkAdmissionEpoch, error) {
	const resource = "pods"
	path := "/api/v1/namespaces/" + fleetDMNamespace + "/" + resource
	policyName := text(policy, "metadata", "name")
	return proveReferenceFenceForRoster(ctx, c, record.AttemptSource, "", policy, receipt, roster,
		func(ctx context.Context, client *http.Client, endpoint *url.URL) error {
			for _, target := range []struct {
				role, claim string
			}{
				{"source", fleetDMMySQLClaim},
				{"destination", record.Witness.Stage.Claim.Name},
			} {
				name := "fleetdm-copy-" + target.role + "-fence-probe"
				body := fleetDMMySQLCopyPod(record.Run, record.Source, record.Witness.Stage.Node, record.Witness.Stage.Claim.Name)
				valueObject(body, "metadata")["name"] = name
				spec := valueObject(body, "spec")
				delete(spec, "initContainers")
				spec["volumes"] = []any{object{"name": "destination", "persistentVolumeClaim": object{"claimName": target.claim}}}
				code, raw, err := benchmarkAdmissionRequest(ctx, client, endpoint, path, http.MethodPost, "application/json", body)
				if err != nil {
					return err
				}
				if !benchmarkDenialMatches(code, raw, "", resource, name, policyName, policyName, fleetDMCopyFenceMessage) {
					return errors.New("a serving API did not enforce the exact Fleet MySQL copy fence")
				}
			}
			return nil
		})
}
