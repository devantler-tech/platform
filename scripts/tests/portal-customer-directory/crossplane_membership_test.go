package portaldirectory

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Crossplane's ZITADEL account may hold exactly IAM_OWNER_VIEWER of the
// instance while its managed resources only observe. The setup CronJob proves it
// with read_crossplane_memberships before it issues the provider a token.

func instanceMembership(user string, roles ...string) map[string]any {
	return map[string]any{
		"user":     map[string]any{"id": user, "organizationId": "admin-org"},
		"instance": true,
		"roles":    roles,
	}
}

func readCrossplaneMemberships(t *testing.T, response any) (string, error) {
	t.Helper()
	data, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(t.TempDir(), "response.json")
	if err := os.WriteFile(fixture, data, 0o600); err != nil {
		t.Fatal(err)
	}
	harness := `set -euo pipefail
fixture=$1
crossplane_account_id=crossplane-user
fail() { printf '%s\n' "$1" >&2; exit 1; }
connect() {
  [[ $1 == zitadel.internal_permission.v2.InternalPermissionService/ListAdministrators ]] || fail 'organization-scoped endpoint is incomplete'
  [[ -z ${api_org:-} ]] || fail 'organization header must be absent'
  jq -e '.pagination == {offset:"0",limit:2,asc:true} and
    .filters == [{inUserIdsFilter:{ids:["crossplane-user"]}}] and
    (keys | sort) == ["filters","pagination"]' <<< "$2" >/dev/null || fail 'unexpected membership query'
  cat "$fixture"
}
`
	cmd := exec.Command("bash", "-s", "--", fixture)
	cmd.Stdin = strings.NewReader(harness + producerFunction(t, "read_crossplane_memberships") + "\nread_crossplane_memberships\n")
	output, runErr := cmd.CombinedOutput()
	return strings.TrimSpace(string(output)), runErr
}

func TestCrossplaneMembershipAcceptsOnlyTheInstanceViewerRole(t *testing.T) {
	row := instanceMembership("crossplane-user", "IAM_OWNER_VIEWER")
	for _, total := range []any{"1", 1} {
		output, err := readCrossplaneMemberships(t, membershipResponse([]any{row}, total))
		if err != nil {
			t.Fatalf("intended membership failed: %v: %s", err, output)
		}
		if output != `["IAM_OWNER_VIEWER"]` {
			t.Fatalf("unexpected normalized membership: %s", output)
		}
	}
}

func TestCrossplaneMembershipAcceptsAProvedEmptyResult(t *testing.T) {
	for _, response := range []any{
		membershipResponse([]any{}, "0"),
		map[string]any{"pagination": map[string]any{"appliedLimit": "2"}}, // Native protobuf zero/repeated omission.
	} {
		output, err := readCrossplaneMemberships(t, response)
		if err != nil || output != "[]" {
			t.Fatalf("empty result failed: %v: %s", err, output)
		}
	}
}

func TestCrossplaneMembershipRejectsWriteRolesAndUnexaminedPermissions(t *testing.T) {
	intended := instanceMembership("crossplane-user", "IAM_OWNER_VIEWER")
	for name, response := range map[string]any{
		"instance owner":            membershipResponse([]any{instanceMembership("crossplane-user", "IAM_OWNER")}, "1"),
		"extra instance role":       membershipResponse([]any{instanceMembership("crossplane-user", "IAM_OWNER_VIEWER", "IAM_OWNER")}, "1"),
		"organization membership":   membershipResponse([]any{organizationMembership("crossplane-user", "customers", "ORG_OWNER")}, "1"),
		"extra beyond first page":   membershipResponse([]any{intended}, "2"),
		"hidden permission":         membershipResponse([]any{}, "1"),
		"wrong user":                membershipResponse([]any{instanceMembership("other-user", "IAM_OWNER_VIEWER")}, "1"),
		"instance flag false":       membershipResponse([]any{map[string]any{"user": map[string]any{"id": "crossplane-user"}, "instance": false, "roles": []string{"IAM_OWNER_VIEWER"}}}, "1"),
		"instance and organization": membershipResponse([]any{map[string]any{"user": map[string]any{"id": "crossplane-user"}, "instance": true, "organization": map[string]any{"id": "customers"}, "roles": []string{"IAM_OWNER_VIEWER"}}}, "1"),
		"count missing rows":        membershipResponse([]any{intended}, "0"),
		"duplicate rows":            membershipResponse([]any{intended, intended}, "1"),
		"null rows":                 membershipResponse(nil, "0"),
		"negative count":            membershipResponse([]any{}, "-1"),
		"fractional count":          membershipResponse([]any{}, 0.5),
		"missing pagination":        map[string]any{"administrators": []any{}},
		"zero page limit":           map[string]any{"pagination": map[string]any{"totalResult": "0", "appliedLimit": "0"}},
		"unverified response shape": map[string]any{"result": []any{}},
	} {
		t.Run(name, func(t *testing.T) {
			if output, err := readCrossplaneMemberships(t, response); err == nil {
				t.Fatalf("excessive or unproven membership accepted: %s", output)
			}
		})
	}
}
