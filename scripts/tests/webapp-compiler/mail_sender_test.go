package compiler_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
)

// mailRole is the part of a rendered mail sender's AWS role that decides who may send, and what.
type mailRole struct {
	subject string
	tags    map[string]string
	policy  mailPolicy
}

type mailPolicy struct {
	Statement []struct {
		Effect    string
		Action    []string
		Resource  []string
		Condition map[string]map[string]string
	}
}

// fill puts the role's tags in place of the variables, as AWS does.
func (r mailRole) fill(text string) string {
	for name, value := range r.tags {
		text = strings.ReplaceAll(text, "${aws:PrincipalTag/"+name+"}", value)
	}
	return text
}

// allows evaluates the rendered policy the way AWS does for the condition operators it uses: a role's
// tags fill in the variables, every condition must hold, and an unknown operator is a failed test.
func (r mailRole) allows(t *testing.T, action, resource string, request map[string][]string) bool {
	t.Helper()
	for _, statement := range r.policy.Statement {
		if statement.Effect != "Allow" {
			t.Fatalf("the evaluation here only knows Allow, not %q", statement.Effect)
		}
		matches := slices.Contains(statement.Action, action) && slices.ContainsFunc(statement.Resource, func(allowed string) bool {
			return r.fill(allowed) == resource
		})
		for operator, conditions := range statement.Condition {
			for key, want := range conditions {
				want = r.fill(want)
				got, sent := request[key]
				differs := slices.ContainsFunc(got, func(value string) bool { return value != want })
				switch operator {
				case "StringEquals":
					matches = matches && len(got) == 1 && !differs
				case "ForAllValues:StringEquals":
					matches = matches && !differs
				case "Null":
					matches = matches && sent == (want == "false")
				default:
					t.Fatalf("the evaluation here does not know the operator %q", operator)
				}
			}
		}
		if matches {
			return true
		}
	}
	return false
}

func renderMailSender(t *testing.T, project string) (map[string]unstructured.Unstructured, mailRole) {
	t.Helper()
	root, assets := os.Getenv("PLATFORM_TEST_ROOT"), os.Getenv("KUBEBUILDER_ASSETS")
	if !filepath.IsAbs(root) || !filepath.IsAbs(assets) {
		t.Fatal("explicit source root and verified kubectl assets are required")
	}
	out, err := exec.CommandContext(t.Context(), filepath.Join(assets, "kubectl"), "kustomize",
		filepath.Join(root, "scripts/tests/mail-sender", project)).Output()
	if err != nil {
		t.Fatalf("render the sender of %s: %v", project, err)
	}
	if bytes.Contains(out, []byte("PROJECT")) || bytes.Contains(out, []byte("RECIPIENT")) {
		t.Fatalf("the declaration of %s left a placeholder behind", project)
	}
	objects := map[string]unstructured.Unstructured{}
	decoder := yamlutil.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		var object unstructured.Unstructured
		if err := decoder.Decode(&object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		objects[object.GetKind()+"/"+object.GetNamespace()+"/"+object.GetName()] = object
	}

	object, found := objects["Role/aws/mail-sender-"+project]
	if !found {
		t.Fatalf("no AWS role for %s in %v", project, objects)
	}
	var spec struct {
		Spec struct {
			ForProvider struct {
				AssumeRolePolicy string            `json:"assumeRolePolicy"`
				Tags             map[string]string `json:"tags"`
				InlinePolicy     []struct {
					Policy string `json:"policy"`
				} `json:"inlinePolicy"`
			} `json:"forProvider"`
		} `json:"spec"`
	}
	raw, err := object.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	if len(spec.Spec.ForProvider.InlinePolicy) != 1 {
		t.Fatal("the role must carry the mail policy and nothing else")
	}
	role := mailRole{tags: spec.Spec.ForProvider.Tags}
	if err := json.Unmarshal([]byte(spec.Spec.ForProvider.InlinePolicy[0].Policy), &role.policy); err != nil {
		t.Fatal(err)
	}
	var trust struct {
		Statement []struct {
			Action    string
			Principal map[string]string
			Condition map[string]map[string]string
		}
	}
	if err := json.Unmarshal([]byte(spec.Spec.ForProvider.AssumeRolePolicy), &trust); err != nil {
		t.Fatal(err)
	}
	const issuer = "oidc.platform.devantler.tech"
	if len(trust.Statement) != 1 || trust.Statement[0].Action != "sts:AssumeRoleWithWebIdentity" ||
		trust.Statement[0].Principal["Federated"] != "arn:aws:iam::939001610192:oidc-provider/"+issuer ||
		trust.Statement[0].Condition["StringEquals"][issuer+":aud"] != "sts.amazonaws.com" {
		t.Fatalf("only a token from our own cluster, made for AWS, may open the role: %+v", trust)
	}
	role.subject = trust.Statement[0].Condition["StringEquals"][issuer+":sub"]
	return objects, role
}

// Two made-up projects each declare a sender. Each can write from its own address to its own customer,
// and to nobody else, as nobody else.
func TestMailSenderKeepsProjectsApart(t *testing.T) {
	const domain = "arn:aws:ses:eu-central-1:939001610192:identity/devantler.tech"
	const settings = "arn:aws:ses:eu-central-1:939001610192:configuration-set/mail-sender-"
	const send = "ses:SendRawEmail"
	mail := func(tenant, from, to string) map[string][]string {
		return map[string][]string{
			"ses:TenantName":      {tenant},
			"ses:FromAddress":     {from + "@send.devantler.tech"},
			"ses:FeedbackAddress": {"postmaster@devantler.tech"},
			"ses:Recipients":      {to},
		}
	}
	recipients := map[string]string{
		"corner-bakery": "hello@corner-bakery.example",
		"harbour-gym":   "front-desk@harbour-gym.example",
	}
	for project, other := range map[string]string{"corner-bakery": "harbour-gym", "harbour-gym": "corner-bakery"} {
		t.Run(project, func(t *testing.T) {
			objects, role := renderMailSender(t, project)
			if want := "system:serviceaccount:" + project + ":mail-sender"; role.subject != want {
				t.Fatalf("the role opens for %q, not %q", role.subject, want)
			}
			if !role.allows(t, send, domain, mail(project, project, recipients[project])) {
				t.Fatal("the project cannot write to its own customer")
			}
			if !role.allows(t, send, settings+project, mail(project, project, recipients[project])) {
				t.Fatal("the project cannot use its own configuration set")
			}
			if role.allows(t, send, settings+other, mail(project, project, recipients[project])) {
				t.Error("the project can use the other's configuration set")
			}
			refused := map[string]map[string][]string{
				"as the other project":     mail(other, other, recipients[other]),
				"from the other's address": mail(project, other, recipients[project]),
				"on the other's account":   mail(other, project, recipients[project]),
				"to the other's customer":  mail(project, project, recipients[other]),
			}
			for _, key := range []string{"ses:TenantName", "ses:FromAddress", "ses:FeedbackAddress", "ses:Recipients"} {
				request := mail(project, project, recipients[project])
				delete(request, key)
				refused["without "+key] = request
			}
			copied := mail(project, project, recipients[project])
			copied["ses:Recipients"] = append(copied["ses:Recipients"], "somebody@else.example")
			refused["with a copy to somebody else"] = copied
			bounced := mail(project, project, recipients[project])
			bounced["ses:FeedbackAddress"] = []string{recipients[project]}
			refused["with bounces we never see"] = bounced
			for name, request := range refused {
				if role.allows(t, send, domain, request) {
					t.Errorf("the project can send %s", name)
				}
			}
			if role.allows(t, "ses:DeleteTenant", domain, mail(project, project, recipients[project])) {
				t.Error("the project can do more than send")
			}

			// SES only accepts the tenant when the mail domain and a configuration set are linked to it.
			for name, linked := range map[string]string{
				"Tenant/aws/mail-sender-" + project:                                           "",
				"TenantResourceAssociation/aws/mail-sender-" + project:                        domain,
				"TenantResourceAssociation/aws/mail-sender-" + project + "-configuration-set": settings + project,
			} {
				object := objects[name].Object
				tenant, _, _ := unstructured.NestedString(object, "spec", "forProvider", "tenantName")
				resource, _, _ := unstructured.NestedString(object, "spec", "forProvider", "resourceArn")
				if tenant != project || resource != linked {
					t.Errorf("%s links %q to tenant %q", name, resource, tenant)
				}
			}
			configuration, found := objects["ConfigurationSet/aws/mail-sender-"+project]
			if !found {
				t.Error("the project has no configuration set")
			}
			// The provider fails on a configuration set that leaves this out, and never creates it.
			reasons, _, _ := unstructured.NestedStringSlice(configuration.Object, "spec", "forProvider", "suppressionOptions", "suppressedReasons")
			if !slices.Equal(reasons, []string{"BOUNCE", "COMPLAINT"}) {
				t.Errorf("the configuration set stops writing to an address after %q", reasons)
			}
			network := objects["CiliumClusterwideNetworkPolicy//mail-sender-"+project]
			selector, _, _ := unstructured.NestedStringMap(network.Object, "spec", "endpointSelector", "matchLabels")
			if len(selector) != 2 || selector["k8s:io.kubernetes.pod.namespace"] != project ||
				selector["io.cilium.k8s.policy.serviceaccount"] != "mail-sender" {
				t.Errorf("the network rule opens for %v", selector)
			}
			// Without a DNS rule, Cilium never learns Amazon's addresses and blocks every send.
			egress, _, _ := unstructured.NestedSlice(network.Object, "spec", "egress")
			if !slices.ContainsFunc(egress, func(rule any) bool {
				ports, _, _ := unstructured.NestedSlice(rule.(map[string]any), "toPorts")
				return slices.ContainsFunc(ports, func(port any) bool {
					dns, _, _ := unstructured.NestedSlice(port.(map[string]any), "rules", "dns")
					return len(dns) > 0
				})
			}) {
				t.Error("the network rule doesn't let Cilium read the lookups")
			}
			if len(objects) != 6 {
				t.Errorf("a sender is six objects, not %d", len(objects))
			}
		})
	}
}
