package namespaceinventory

import (
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

func TestCNPGProofRetirementAdmissionRequiresExactScope(t *testing.T) {
	const pv = "pvc-84464829-5cc0-4184-8110-404a588ecab0"
	const claim = "recovered-1"
	for _, trial := range []struct {
		name, key, value, priorRun, pv, claim string
		want                                  bool
	}{
		{name: "valid", priorRun: "99", pv: pv, claim: claim, want: true},
		{name: "foreign database", key: "LONGHORN_V2_DATABASE", value: "portal-db", priorRun: "99", pv: pv, claim: claim},
		{name: "observer", key: "LONGHORN_V2_OPERATION", value: "observe-cnpg-proof-retirement", priorRun: "99", pv: pv, claim: claim},
		{name: "retry", key: "GITHUB_RUN_ATTEMPT", value: "2", priorRun: "99", pv: pv, claim: claim},
		{name: "node supplied", key: "LONGHORN_V2_NODE", value: "worker", priorRun: "99", pv: pv, claim: claim},
		{name: "current run", priorRun: "100", pv: pv, claim: claim},
		{name: "invalid original run", priorRun: "0099", pv: pv, claim: claim},
		{name: "foreign PV", priorRun: "99", pv: "manual", claim: claim},
		{name: "foreign claim path", priorRun: "99", pv: pv, claim: "../recovered-1"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			env := nativeSeedAdmissionDispatch()
			env["LONGHORN_V2_OPERATION"] = "retire-cnpg-proof"
			env["LONGHORN_V2_CONFIRM"] = "retire-cnpg-proof:umami-db:" + strings.Repeat("a", 64)
			env["LONGHORN_V2_DATABASE"], env["GITHUB_RUN_ID"] = "umami-db", "100"
			if trial.key != "" {
				env[trial.key] = trial.value
			}
			_, _, err := LoadCNPGProofRetirementAdmissionClient(func(key string) string { return env[key] },
				netip.MustParseAddr("203.0.113.10"), trial.priorRun, trial.pv, trial.claim)
			if err == nil || (err.Error() == "fixed benchmark admission credentials and direct IPv4 peer are required") != trial.want {
				t.Fatalf("admitted=%t: %v", trial.want, err)
			}
		})
	}
}

func TestCNPGProofRetirementDirectAPIRejectsEverythingOutsideExactDryRuns(t *testing.T) {
	const peerHost = "203.0.113.10:6443"
	const pv = "/api/v1/persistentvolumes"
	const pvc = "/api/v1/namespaces/longhorn-db-proof-umami-db-99/persistentvolumeclaims"
	const dn = "?dryRun=All"
	for _, trial := range []struct {
		method, path, query, contentType string
		allowed                          bool
	}{
		{"POST", pv, dn, "application/json", true},
		{"POST", pvc, dn, "application/json", true},
		{"PATCH", pv + "/pvc-exact", dn, "application/json-patch+json", true},
		{"PATCH", pvc + "/recovered-1", dn, "application/json-patch+json", true},
		{"PATCH", pv + "/pvc-other", dn, "application/json-patch+json", false},
		{"PATCH", pvc + "/recovered-2", dn, "application/json-patch+json", false},
		{"PATCH", pvc + "/%72ecovered-1", dn, "application/json-patch+json", false},
		{"PATCH", pvc + "/recovered-1", "", "application/json-patch+json", false},
		{"PATCH", pvc + "/recovered-1", dn, "application/merge-patch+json", false},
		{"POST", "/api/v1/namespaces/umami/persistentvolumeclaims", dn, "application/json", false},
		{"POST", pv, dn + "&dryRun=", "application/json", false},
		{"DELETE", pv + "/pvc-exact", dn, "application/json", false},
	} {
		t.Run(trial.method+trial.path+trial.query+trial.contentType, func(t *testing.T) {
			called := false
			peer := directAPIPeer{host: peerHost, proofRetirement: proofRetirementDryRuns{pvc, pv + "/pvc-exact", pvc + "/recovered-1"},
				transport: transportFunc(func(*http.Request) (*http.Response, error) {
					called = true
					return &http.Response{StatusCode: http.StatusOK}, nil
				})}
			req, err := http.NewRequestWithContext(t.Context(), trial.method, "https://"+peerHost+trial.path+trial.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", trial.contentType)
			_, err = peer.RoundTrip(req)
			if called != trial.allowed || (err == nil) != trial.allowed {
				t.Fatalf("allowed=%t, attempted=%t, err=%v", trial.allowed, called, err)
			}
		})
	}
}
