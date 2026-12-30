package portaldirectory

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The read-only ZITADEL accounts may each hold exactly one role that changes nothing:
// Crossplane's IAM_OWNER_VIEWER of the instance while its managed resources only
// observe, and the website's check of closed customer sign-ins ORG_OWNER_VIEWER of
// the Customers organization. The setup CronJob proves it with
// read_viewer_memberships before it issues either of them a token.

func instanceMembership(user string, roles ...string) map[string]any {
	return map[string]any{
		"user":     map[string]any{"id": user, "organizationId": "admin-org"},
		"instance": true,
		"roles":    roles,
	}
}

// viewers holds, for each role a read-only account may have, its one intended row.
func viewers() map[string]map[string]any {
	return map[string]map[string]any{
		"IAM_OWNER_VIEWER": instanceMembership("viewer-user", "IAM_OWNER_VIEWER"),
		"ORG_OWNER_VIEWER": organizationMembership("viewer-user", "viewer-org", "ORG_OWNER_VIEWER"),
	}
}

func readViewerMemberships(t *testing.T, role string, response any) (string, error) {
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
viewer=viewer viewer_id=viewer-user viewer_org=viewer-org viewer_role=$2
fail() { printf '%s\n' "$1" >&2; exit 1; }
connect() {
  [[ $1 == zitadel.internal_permission.v2.InternalPermissionService/ListAdministrators ]] || fail 'organization-scoped endpoint is incomplete'
  [[ -z ${api_org:-} ]] || fail 'organization header must be absent'
  jq -e '.pagination == {offset:"0",limit:2,asc:true} and
    .filters == [{inUserIdsFilter:{ids:["viewer-user"]}}] and
    (keys | sort) == ["filters","pagination"]' <<< "$2" >/dev/null || fail 'unexpected membership query'
  cat "$fixture"
}
`
	cmd := exec.Command("bash", "-s", "--", fixture, role)
	cmd.Stdin = strings.NewReader(harness + producerFunction(t, "read_viewer_memberships") + "\nread_viewer_memberships\n")
	output, runErr := cmd.CombinedOutput()
	return strings.TrimSpace(string(output)), runErr
}

func TestViewerMembershipAcceptsOnlyItsOwnReadOnlyRole(t *testing.T) {
	for role, row := range viewers() {
		for _, total := range []any{"1", 1} {
			output, err := readViewerMemberships(t, role, membershipResponse([]any{row}, total))
			if err != nil {
				t.Fatalf("%s: intended membership failed: %v: %s", role, err, output)
			}
			if output != `["`+role+`"]` {
				t.Fatalf("%s: unexpected normalized membership: %s", role, output)
			}
		}
	}
}

func TestViewerMembershipAcceptsAProvedEmptyResult(t *testing.T) {
	for role := range viewers() {
		for _, response := range []any{
			membershipResponse([]any{}, "0"),
			map[string]any{"pagination": map[string]any{"appliedLimit": "2"}}, // Native protobuf zero/repeated omission.
		} {
			output, err := readViewerMemberships(t, role, response)
			if err != nil || output != "[]" {
				t.Fatalf("%s: empty result failed: %v: %s", role, err, output)
			}
		}
	}
}

func TestViewerMembershipRejectsWriteRolesAndUnexaminedPermissions(t *testing.T) {
	for role, intended := range viewers() {
		changed := func(key string, value any) map[string]any {
			row := maps.Clone(intended)
			row[key] = value
			return row
		}
		cases := map[string]any{
			"instance owner":            membershipResponse([]any{instanceMembership("viewer-user", "IAM_OWNER")}, "1"),
			"organization owner":        membershipResponse([]any{organizationMembership("viewer-user", "viewer-org", "ORG_OWNER")}, "1"),
			"user manager":              membershipResponse([]any{changed("roles", []string{"ORG_USER_MANAGER"})}, "1"),
			"extra role":                membershipResponse([]any{changed("roles", []string{role, "ORG_USER_MANAGER"})}, "1"),
			"extra beyond first page":   membershipResponse([]any{intended}, "2"),
			"hidden permission":         membershipResponse([]any{}, "1"),
			"wrong user":                membershipResponse([]any{changed("user", map[string]any{"id": "other-user"})}, "1"),
			"instance and organization": membershipResponse([]any{map[string]any{"user": map[string]any{"id": "viewer-user"}, "instance": true, "organization": map[string]any{"id": "viewer-org"}, "roles": []string{role}}}, "1"),
			"project as well":           membershipResponse([]any{changed("project", map[string]any{"id": "project"})}, "1"),
			"count missing rows":        membershipResponse([]any{intended}, "0"),
			"duplicate rows":            membershipResponse([]any{intended, intended}, "1"),
			"null rows":                 membershipResponse(nil, "0"),
			"negative count":            membershipResponse([]any{}, "-1"),
			"fractional count":          membershipResponse([]any{}, 0.5),
			"missing pagination":        map[string]any{"administrators": []any{}},
			"zero page limit":           map[string]any{"pagination": map[string]any{"totalResult": "0", "appliedLimit": "0"}},
			"unverified response shape": map[string]any{"result": []any{}},
		}
		for other, row := range viewers() {
			if other != role {
				cases["the other account's role"] = membershipResponse([]any{row}, "1")
			}
		}
		if role == "IAM_OWNER_VIEWER" {
			cases["instance flag false"] = membershipResponse([]any{changed("instance", false)}, "1")
		} else {
			cases["another organization"] = membershipResponse([]any{organizationMembership("viewer-user", "admin-org", role)}, "1")
		}
		for name, response := range cases {
			t.Run(role+"/"+name, func(t *testing.T) {
				if output, err := readViewerMemberships(t, role, response); err == nil {
					t.Fatalf("excessive or unproven membership accepted: %s", output)
				}
			})
		}
	}
	// Not even a complete, matching answer makes a role that can write acceptable.
	for role, row := range map[string]any{
		"IAM_OWNER":        instanceMembership("viewer-user", "IAM_OWNER"),
		"ORG_USER_MANAGER": organizationMembership("viewer-user", "viewer-org", "ORG_USER_MANAGER"),
	} {
		if output, err := readViewerMemberships(t, role, membershipResponse([]any{row}, "1")); err == nil {
			t.Fatalf("%s was accepted as a role that only reads: %s", role, output)
		}
	}
}

func TestExactlyTwoAccountsAreKeptAndBothOnlyRead(t *testing.T) {
	calls := regexp.MustCompile(`(?m)^keep_viewer (\S+) .*\\\n  (\S+) (\S+) (\S+)$`).FindAllStringSubmatch(producerScript(t), -1)
	var got []string
	for _, call := range calls {
		got = append(got, strings.Join([]string{call[1], call[2], call[3], call[4]}, " "))
	}
	want := []string{
		`crossplane "$org_id" IAM_OWNER_VIEWER crossplane-zitadel-token`,
		`customer-retention "$customers_org_id" ORG_OWNER_VIEWER "$retention_token_secret"`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("read-only accounts = %q, want %q", got, want)
	}
}
