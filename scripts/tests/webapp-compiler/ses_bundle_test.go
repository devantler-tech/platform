package compiler_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
)

func TestBusinessSiteSESBundleScope(t *testing.T) {
	root, assets := os.Getenv("PLATFORM_TEST_ROOT"), os.Getenv("KUBEBUILDER_ASSETS")
	if !filepath.IsAbs(root) || !filepath.IsAbs(assets) {
		t.Fatal("explicit source root and verified kubectl assets are required")
	}
	render := func(path string) map[string]unstructured.Unstructured {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), filepath.Join(assets, "kubectl"), "kustomize", filepath.Join(root, path)).Output()
		if err != nil {
			t.Fatalf("the app layer could not be rendered: %v", err)
		}
		objects := map[string]unstructured.Unstructured{}
		decoder := yamlutil.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
		for {
			var obj unstructured.Unstructured
			if err := decoder.Decode(&obj); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if obj.GetKind() == "" {
				continue
			}
			key := obj.GetKind() + "/" + obj.GetNamespace() + "/" + obj.GetName()
			if _, exists := objects[key]; exists {
				t.Fatal("duplicate resource in the app layer")
			}
			objects[key] = obj
		}
		return objects
	}
	const apps = "k8s/providers/hetzner/apps"
	production := render(apps)
	infrastructure := render("k8s/providers/hetzner/infrastructure")
	if infrastructure["ValidatingAdmissionPolicy//business-site-ses-workload"].Object == nil ||
		infrastructure["ValidatingAdmissionPolicyBinding//business-site-ses-workload"].Object == nil {
		t.Fatal("workload admission must be enforced independently of the sender bundle")
	}
	objects := render(apps + "/business-site-ses")
	role := objects["Role/aws/business-site-ses"]
	if len(objects) != 5 || role.GetAPIVersion() != "iam.aws.m.upbound.io/v1beta1" ||
		objects["ServiceAccount/business-site/business-site-ses"].Object == nil ||
		objects["CiliumNetworkPolicy/business-site/business-site-ses"].Object == nil ||
		objects["MutatingAdmissionPolicy//business-site-ses-projection"].Object == nil ||
		objects["MutatingAdmissionPolicyBinding//business-site-ses-projection"].Object == nil {
		t.Fatal("the standalone bundle must render the isolated sender and its admission bindings")
	}
	for key, obj := range objects {
		if !reflect.DeepEqual(production[key].Object, obj.Object) {
			t.Fatalf("the production apps layer does not run the reviewed sender object %s", key)
		}
	}
	trust, _, err := unstructured.NestedString(role.Object, "spec", "forProvider", "assumeRolePolicy")
	if err != nil {
		t.Fatal(err)
	}
	checkSESRolePolicy(t, trust, `{
		"Version":"2012-10-17",
		"Statement":[{
			"Effect":"Allow",
			"Principal":{"Federated":"arn:aws:iam::939001610192:oidc-provider/oidc.platform.devantler.tech"},
			"Action":"sts:AssumeRoleWithWebIdentity",
			"Condition":{"StringEquals":{
				"oidc.platform.devantler.tech:aud":"sts.amazonaws.com",
				"oidc.platform.devantler.tech:sub":"system:serviceaccount:business-site:business-site-ses"
			}}
		}]
	}`)
	inline, _, err := unstructured.NestedSlice(role.Object, "spec", "forProvider", "inlinePolicy")
	if err != nil || len(inline) != 1 {
		t.Fatal("the AWS role must carry only the dedicated mail policy")
	}
	policy, ok := inline[0].(map[string]any)
	if !ok {
		t.Fatal("the AWS role policy did not have the expected shape")
	}
	policyText, ok := policy["policy"].(string)
	if !ok {
		t.Fatal("the AWS role policy could not be read")
	}
	checkSESRolePolicy(t, policyText, `{
		"Version":"2012-10-17",
		"Statement":[{
			"Effect":"Allow",
			"Action":"ses:SendRawEmail",
			"Resource":"arn:aws:ses:eu-central-1:939001610192:identity/devantler.tech",
			"Condition":{
				"StringEquals":{"ses:FromAddress":"no-reply@devantler.tech"},
				"StringEqualsIfExists":{"ses:FeedbackAddress":"no-reply@devantler.tech"}
			}
		}]
	}`)
	egress := objects["CiliumNetworkPolicy/business-site/business-site-ses"]
	spec, ok, err := unstructured.NestedMap(egress.Object, "spec")
	if err != nil || !ok {
		t.Fatal("the sender egress policy could not be read")
	}
	var expectedEgress any
	if err := json.Unmarshal([]byte(`{
		"endpointSelector":{"matchLabels":{
			"app.kubernetes.io/name":"business-site",
			"io.cilium.k8s.policy.serviceaccount":"business-site-ses"
		}},
		"enableDefaultDeny":{"egress":false},
		"egress":[{
			"toFQDNs":[
				{"matchName":"sts.eu-central-1.amazonaws.com"},
				{"matchName":"email.eu-central-1.amazonaws.com"}
			],
			"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]
		},{
			"toFQDNs":[
				{"matchName":"sts.platform.devantler.tech"},
				{"matchName":"api.github.com"},
				{"matchName":"codeload.github.com"}
			],
			"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]
		}]
	}`), &expectedEgress); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(spec, expectedEgress) {
		t.Fatal("the rendered egress must add only regional STS, SES, our token broker and GitHub over HTTPS for the mail service account")
	}
}

func checkSESRolePolicy(t *testing.T, actual, expected string) {
	t.Helper()
	var got, want any
	if err := json.Unmarshal([]byte(actual), &got); err != nil {
		t.Fatal("could not decode the rendered AWS policy")
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal("could not decode the expected AWS policy")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("the rendered AWS policy differs from the dedicated email scope")
	}
}
