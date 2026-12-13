package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

const fleetDMClaimFenceMessage = "The Fleet MySQL claim must bind only to its prepared Longhorn V2 destination"

func fleetDMMySQLClaimFence(run, source, pv string) (object, error) {
	uid, prefixed := strings.CutPrefix(pv, "pvc-")
	if !validBenchmarkOwner(run, source) || !prefixed || !isolationUID.MatchString(uid) {
		return nil, errFleetDMClaimRebind
	}
	owner := run + ":" + source
	policy := corootKeeperClaimFence("lh-fleetdm-claim-"+run, owner, fleetDMMySQLClaim, pv)
	validations := value(policy, "spec", "validations").([]any)
	validation := validations[0].(object)
	validation["message"] = fleetDMClaimFenceMessage
	return fleetDMNamespaceFence(policy, owner), nil
}

func proveFleetDMMySQLClaimFence(ctx context.Context, c client, record fleetDMCutoverRecord, policy object, receipt benchmarkFenceReceipt) error {
	const resource = "persistentvolumeclaims"
	path := "/api/v1/namespaces/" + fleetDMNamespace + "/" + resource
	body := keeperClaimProbe(fleetDMMySQLClaim)
	valueObject(body, "metadata")["namespace"] = fleetDMNamespace
	name := text(policy, "metadata", "name")
	return proveReferenceFenceOnServingAPIs(ctx, c, record.AttemptSource, "", policy, receipt,
		func(ctx context.Context, client *http.Client, endpoint *url.URL) error {
			code, raw, err := benchmarkAdmissionRequest(ctx, client, endpoint, path, http.MethodPost, "application/json", body)
			if err != nil {
				return err
			}
			if !benchmarkDenialMatches(code, raw, "", resource, fleetDMMySQLClaim, name, name, fleetDMClaimFenceMessage) {
				return errors.New("a serving API allowed the FleetDM claim to recreate its original provider binding")
			}
			return nil
		})
}
