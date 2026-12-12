package namespaceinventory

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
)

var cnpgProofRetirementConfirm = regexp.MustCompile(`^retire-cnpg-proof:(customer-identity-db|umami-db|wedding-db):[a-f0-9]{64}$`)
var cnpgProofRetirementClaim = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// LoadCNPGProofRetirementAdmissionClient connects to the already qualified
// API peer. The exact proof receipts supply the only writable dry-run paths.
func LoadCNPGProofRetirementAdmissionClient(getenv func(string) string, ip netip.Addr, originalRun, pv, claim string) (*http.Client, *url.URL, error) {
	const operation = "retire-cnpg-proof"
	fields := cnpgProofRetirementConfirm.FindStringSubmatch(getenv("LONGHORN_V2_CONFIRM"))
	if fields == nil || fields[1] != getenv("LONGHORN_V2_DATABASE") || getenv("LONGHORN_V2_NODE") != "" ||
		!runPattern.MatchString(originalRun) || originalRun == getenv("GITHUB_RUN_ID") ||
		!openBaoStageReclaimPV.MatchString("/api/v1/persistentvolumes/"+pv) || !cnpgProofRetirementClaim.MatchString(claim) {
		return nil, nil, errors.New("protected CNPG proof retirement admission dispatch is unverified")
	}
	for key, want := range map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF":   "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"LONGHORN_V2_OPERATION": operation,
	} {
		if getenv(key) != want {
			return nil, nil, errors.New("protected CNPG proof retirement admission dispatch is unverified")
		}
	}
	config, err := protectedDirectAPIConfig(getenv, ip)
	if err != nil {
		return nil, nil, err
	}
	client, endpoint, err := newProductionClientAt(config, ip, "")
	if err != nil {
		return nil, nil, err
	}
	peer, ok := client.Transport.(directAPIPeer)
	if !ok {
		return nil, nil, errors.New("fixed production direct API transport is required")
	}
	claims := "/api/v1/namespaces/longhorn-db-proof-" + fields[1] + "-" + originalRun + "/persistentvolumeclaims"
	peer.proofRetirement = proofRetirementDryRuns{claims: claims, pv: "/api/v1/persistentvolumes/" + pv, claim: claims + "/" + claim}
	client.Transport = peer
	return client, endpoint, nil
}

type proofRetirementDryRuns struct{ claims, pv, claim string }

func (scope proofRetirementDryRuns) permits(req *http.Request) bool {
	if req.URL.RawPath != "" {
		return false
	}
	switch req.Method {
	case http.MethodPost:
		return req.Header.Get("Content-Type") == "application/json" &&
			(req.URL.Path == "/api/v1/persistentvolumes" || req.URL.Path == scope.claims)
	case http.MethodPatch:
		return req.Header.Get("Content-Type") == "application/json-patch+json" &&
			(req.URL.Path == scope.pv || req.URL.Path == scope.claim)
	default:
		return false
	}
}
