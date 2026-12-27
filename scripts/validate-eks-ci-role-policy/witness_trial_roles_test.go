package main

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The World at Ruin custody witness trial (platform#6395) has two AWS roles. The
// ledger pins their bytes. These tests pin their meaning: exactly which calls each
// role may make, on which table, and who may assume it.
const (
	witnessTrialDirectory = "k8s/bases/infrastructure/tenants/aws/"
	witnessTrialTable     = "arn:aws:dynamodb:eu-central-1:939001610192:table/world-at-ruin-witness-trial"
	witnessRestoredTable  = witnessTrialTable + "-restored"
	witnessCustodianFile  = "role-witness-trial-custodian.yaml"
	witnessLifecycleFile  = "role-witness-trial-lifecycle.yaml"
	githubOIDCProvider    = "token.actions.githubusercontent.com"
)

type witnessStatement struct {
	Sid       string                    `json:"Sid"`
	Effect    string                    `json:"Effect"`
	Principal map[string]string         `json:"Principal"`
	Action    any                       `json:"Action"`
	Resource  any                       `json:"Resource"`
	Condition map[string]map[string]any `json:"Condition"`
}

// witnessGrants maps each resource to the actions a role may take on it.
type witnessGrants map[string][]string

func (grants witnessGrants) allow(action, resource string) bool {
	return slices.Contains(grants[resource], action)
}

func witnessPolicyStatements(t *testing.T, document string) []witnessStatement {
	t.Helper()
	var policy struct {
		Version   string             `json:"Version"`
		Statement []witnessStatement `json:"Statement"`
	}
	// An unknown element, such as NotAction or NotResource, must fail here: this
	// test would otherwise not see the access it gives.
	decoder := json.NewDecoder(strings.NewReader(document))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	if policy.Version != "2012-10-17" || len(policy.Statement) == 0 {
		t.Fatalf("unexpected policy version %q or no statement", policy.Version)
	}

	return policy.Statement
}

func witnessStrings(t *testing.T, value any) []string {
	t.Helper()
	if single, ok := value.(string); ok {
		return []string{single}
	}
	list, ok := value.([]any)
	if !ok || len(list) == 0 {
		t.Fatalf("want a string or a list of strings, got %v", value)
	}
	result := make([]string, 0, len(list))
	for _, item := range list {
		text, isString := item.(string)
		if !isString {
			t.Fatalf("want a string, got %v", item)
		}
		result = append(result, text)
	}

	return result
}

// loadWitnessRole returns a role's single trust statement and everything it grants.
func loadWitnessRole(t *testing.T, file string) (witnessStatement, witnessGrants) {
	t.Helper()
	manifest := fixtureDocument(t, file, readRepositoryFixture(t, witnessTrialDirectory+file))
	metadata, _ := manifest["metadata"].(map[string]any)
	spec, _ := manifest["spec"].(map[string]any)
	provider, _ := spec["forProvider"].(map[string]any)
	// An external-name annotation could point at another role, and initProvider could
	// attach a policy that forProvider does not show.
	for _, part := range []struct {
		fields map[string]any
		want   []string
	}{
		{metadata, []string{"labels", "name", "namespace"}},
		{spec, []string{"forProvider", "providerConfigRef"}},
	} {
		if got := slices.Sorted(maps.Keys(part.fields)); !slices.Equal(got, part.want) {
			t.Fatalf("%s sets %v, want exactly %v", file, got, part.want)
		}
	}
	// A managed policy would add access that the inline policy does not show.
	fields := slices.Sorted(maps.Keys(provider))
	if want := []string{"assumeRolePolicy", "description", "inlinePolicy", "maxSessionDuration"}; !slices.Equal(fields, want) {
		t.Fatalf("%s sets %v, want exactly %v", file, fields, want)
	}
	if provider["maxSessionDuration"] != 3600 {
		t.Fatalf("%s allows sessions of %v seconds, want AWS's minimum cap of 3600", file, provider["maxSessionDuration"])
	}
	trustDocument, _ := provider["assumeRolePolicy"].(string)
	trust := witnessPolicyStatements(t, trustDocument)
	if len(trust) != 1 {
		t.Fatalf("%s has %d trust statements, want one", file, len(trust))
	}
	inline, _ := provider["inlinePolicy"].([]any)
	if len(inline) != 1 {
		t.Fatalf("%s has %d inline policies, want one", file, len(inline))
	}
	entry, _ := inline[0].(map[string]any)
	document, _ := entry["policy"].(string)
	grants := witnessGrants{}
	for _, statement := range witnessPolicyStatements(t, document) {
		// A Deny only takes access away. TestWitnessCustodianCannotUseTransactions pins the one there is.
		if statement.Effect == "Deny" {
			continue
		}
		if statement.Effect != "Allow" || statement.Principal != nil || statement.Condition != nil {
			t.Fatalf("%s: statement %s must be a plain Allow", file, statement.Sid)
		}
		for _, resource := range witnessStrings(t, statement.Resource) {
			grants[resource] = append(grants[resource], witnessStrings(t, statement.Action)...)
		}
	}
	for resource, actions := range grants {
		slices.Sort(actions)
		if strings.ContainsAny(resource+strings.Join(actions, ""), "*?") {
			t.Errorf("%s: wildcard in %v on %s", file, actions, resource)
		}
	}

	return trust[0], grants
}

func TestWitnessTrialRolesGrantExactlyTheReviewedCalls(t *testing.T) {
	for file, want := range map[string]witnessGrants{
		witnessCustodianFile: {
			witnessTrialTable:    {"dynamodb:DescribeTable", "dynamodb:GetItem", "dynamodb:PutItem"},
			witnessRestoredTable: {"dynamodb:DescribeTable"},
		},
		witnessLifecycleFile: {
			witnessTrialTable: {
				"dynamodb:CreateTable", "dynamodb:DeleteItem", "dynamodb:DeleteTable",
				"dynamodb:DescribeContinuousBackups", "dynamodb:DescribeTable", "dynamodb:GetItem",
				"dynamodb:RestoreTableToPointInTime", "dynamodb:UpdateContinuousBackups", "dynamodb:UpdateTable",
			},
			witnessRestoredTable: {
				"dynamodb:BatchWriteItem", "dynamodb:DeleteItem", "dynamodb:DeleteTable",
				"dynamodb:DescribeTable", "dynamodb:GetItem", "dynamodb:PutItem",
				"dynamodb:Query", "dynamodb:Scan", "dynamodb:UpdateItem",
			},
		},
	} {
		t.Run(file, func(t *testing.T) {
			if _, got := loadWitnessRole(t, file); !maps.EqualFunc(got, want, slices.Equal) {
				t.Errorf("grants\n%v\nwant\n%v", got, want)
			}
		})
	}
}

// Each case is something the trial relies on being refused, or a way to use a role
// for more than the trial.
func TestWitnessTrialRolesRefuseEverythingElse(t *testing.T) {
	const otherTable = "arn:aws:dynamodb:eu-central-1:939001610192:table/another-table"
	otherRegion := strings.Replace(witnessTrialTable, "eu-central-1", "us-east-1", 1)
	type attempt struct{ why, action, resource string }
	shared := []attempt{
		{"read another table", "dynamodb:GetItem", otherTable},
		{"delete another table", "dynamodb:DeleteTable", otherTable},
		{"reach the same name in another region", "dynamodb:DescribeTable", otherRegion},
		{"share the table with another account", "dynamodb:PutResourcePolicy", witnessTrialTable},
		{"let records expire", "dynamodb:UpdateTimeToLive", witnessTrialTable},
		{"copy the table to S3", "dynamodb:ExportTableToPointInTime", witnessTrialTable},
		{"copy the table to another region", "dynamodb:CreateTableReplica", witnessTrialTable},
		{"keep a paid backup", "dynamodb:CreateBackup", witnessTrialTable},
		{"replace a record without the adapter", "dynamodb:UpdateItem", witnessTrialTable},
		{"write in batches with BatchWriteItem", "dynamodb:BatchWriteItem", witnessTrialTable},
		{"create a role", "iam:CreateRole", "arn:aws:iam::939001610192:role/world-at-ruin-witness-trial-custodian"},
		{"widen its own role", "iam:PutRolePolicy", "arn:aws:iam::939001610192:role/world-at-ruin-witness-trial-lifecycle"},
		{"trust another issuer", "iam:CreateOpenIDConnectProvider", "arn:aws:iam::939001610192:oidc-provider/example.com"},
		{"become another role", "sts:AssumeRole", "arn:aws:iam::939001610192:role/eks-ci"},
	}
	for file, attempts := range map[string][]attempt{
		witnessCustodianFile: {
			{"delete a record", "dynamodb:DeleteItem", witnessTrialTable},
			{"delete the table", "dynamodb:DeleteTable", witnessTrialTable},
			{"change the table", "dynamodb:UpdateTable", witnessTrialTable},
			{"turn recovery off", "dynamodb:UpdateContinuousBackups", witnessTrialTable},
			{"restore the table", "dynamodb:RestoreTableToPointInTime", witnessTrialTable},
			{"list every record", "dynamodb:Scan", witnessTrialTable},
			{"read the restored copy", "dynamodb:GetItem", witnessRestoredTable},
			{"write to the restored copy", "dynamodb:PutItem", witnessRestoredTable},
		},
		witnessLifecycleFile: {
			{"forge a witness record", "dynamodb:PutItem", witnessTrialTable},
			{"list every record", "dynamodb:Scan", witnessTrialTable},
			{"restore the restored copy", "dynamodb:RestoreTableToPointInTime", witnessRestoredTable},
			{"change the restored copy", "dynamodb:UpdateTable", witnessRestoredTable},
			{"create a table under the restored name", "dynamodb:CreateTable", witnessRestoredTable},
		},
	} {
		t.Run(file, func(t *testing.T) {
			_, grants := loadWitnessRole(t, file)
			// Control: the same lookup must find a call that the role does hold.
			if !grants.allow("dynamodb:DescribeTable", witnessTrialTable) {
				t.Fatal("the lookup misses a granted call, so its refusals prove nothing")
			}
			for _, try := range slices.Concat(shared, attempts) {
				if grants.allow(try.action, try.resource) {
					t.Errorf("may %s: %s on %s", try.why, try.action, try.resource)
				}
			}
		})
	}
}

// A transaction needs no action of its own: AWS checks each part of it as a plain
// GetItem or PutItem. Without this Deny the custodian could replace many records at
// once, although it holds no batch action.
func TestWitnessCustodianCannotUseTransactions(t *testing.T) {
	manifest := fixtureDocument(t, witnessCustodianFile, readRepositoryFixture(t, witnessTrialDirectory+witnessCustodianFile))
	provider := manifest["spec"].(map[string]any)["forProvider"].(map[string]any)
	document, _ := provider["inlinePolicy"].([]any)[0].(map[string]any)["policy"].(string)
	denied := make([]witnessStatement, 0, 1)
	for _, statement := range witnessPolicyStatements(t, document) {
		if statement.Effect == "Deny" {
			denied = append(denied, statement)
		}
	}
	want := []witnessStatement{{
		Sid: "RefuseTransactions", Effect: "Deny", Resource: witnessTrialTable,
		Action: []any{"dynamodb:GetItem", "dynamodb:PutItem"},
		Condition: map[string]map[string]any{"ForAnyValue:StringEquals": {
			"dynamodb:EnclosingOperation": []any{"TransactGetItems", "TransactWriteItems"},
		}},
	}}
	if !reflect.DeepEqual(denied, want) {
		t.Errorf("denied %+v, want %+v", denied, want)
	}
}

func TestWitnessTrialRolesTrustOnlyTheReviewedIdentity(t *testing.T) {
	var issuer struct {
		Spec struct {
			ForProvider struct {
				URL       string   `yaml:"url"`
				Audiences []string `yaml:"clientIdList"`
			} `yaml:"forProvider"`
		} `yaml:"spec"`
	}
	manifest := readRepositoryFixture(t, witnessTrialDirectory+"open-id-connect-provider-witness-trial.yaml")
	if err := yaml.Unmarshal(manifest, &issuer); err != nil {
		t.Fatal(err)
	}
	const audience = "urn:world-at-ruin:custody-witness-fixture"
	host := strings.TrimPrefix(issuer.Spec.ForProvider.URL, "https://")
	if host == issuer.Spec.ForProvider.URL || !strings.HasSuffix(host, ".r2.dev") || strings.Contains(host, "/") {
		t.Fatalf("unexpected issuer %q", issuer.Spec.ForProvider.URL)
	}
	if !slices.Equal(issuer.Spec.ForProvider.Audiences, []string{audience}) {
		t.Fatalf("issuer audiences %v, want only %s", issuer.Spec.ForProvider.Audiences, audience)
	}

	for file, want := range map[string]struct {
		provider string
		claims   map[string]any
	}{
		witnessCustodianFile: {host, map[string]any{
			host + ":aud": audience,
			host + ":sub": "spiffe://war-fixture.test/role/custodian",
		}},
		witnessLifecycleFile: {githubOIDCProvider, map[string]any{
			githubOIDCProvider + ":aud":              "sts.amazonaws.com",
			githubOIDCProvider + ":sub":              "repo:devantler-tech@178524219/world-at-ruin@1303188705:ref:refs/heads/main",
			githubOIDCProvider + ":job_workflow_ref": "devantler-tech/world-at-ruin/.github/workflows/custody-witness-trial-job.yaml@refs/heads/main",
			githubOIDCProvider + ":actor_id":         "26203420",
		}},
	} {
		t.Run(file, func(t *testing.T) {
			trust, _ := loadWitnessRole(t, file)
			if trust.Effect != "Allow" || trust.Action != "sts:AssumeRoleWithWebIdentity" || trust.Resource != nil {
				t.Errorf("unexpected trust statement %+v", trust)
			}
			principal := map[string]string{"Federated": "arn:aws:iam::939001610192:oidc-provider/" + want.provider}
			if !maps.Equal(trust.Principal, principal) {
				t.Errorf("trusts %v, want %v", trust.Principal, principal)
			}
			// Only an exact match counts. A StringLike condition could hide a wildcard.
			if len(trust.Condition) != 1 || !maps.Equal(trust.Condition["StringEquals"], want.claims) {
				t.Errorf("trust conditions %v, want exactly StringEquals %v", trust.Condition, want.claims)
			}
		})
	}
}
