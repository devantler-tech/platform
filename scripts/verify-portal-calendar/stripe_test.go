package main

import (
	"errors"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestCompanyStripeProbeProjectsOnlyTheTwoTestInputs(t *testing.T) {
	const provider = "company-stripe-test"
	const name = provider + "-check-108"
	check, err := selectProviderCheck(provider, "")
	if err != nil {
		t.Fatal(err)
	}
	check.image = fixtureImage()
	resources, err := decodeResources(name, check)
	if err != nil {
		t.Fatal(err)
	}
	assertFixtureJob(t, resources[0], provider, provider, name, "business-site-company-stripe-test-verifier")
	projection := resources[1].Object
	store, _, _ := unstructured.NestedString(projection, "spec", "secretStoreRef", "name")
	refresh, _, _ := unstructured.NestedString(projection, "spec", "refreshPolicy")
	immutable, _, _ := unstructured.NestedBool(projection, "spec", "target", "immutable")
	owner, _, _ := unstructured.NestedString(projection, "spec", "target", "creationPolicy")
	target, _, _ := unstructured.NestedStringMap(projection, "spec", "target", "template", "data")
	data, _, _ := unstructured.NestedSlice(projection, "spec", "data")
	wantData := []any{
		map[string]any{"secretKey": "api_key", "remoteRef": map[string]any{
			"key": "apps/business-site/stripe-test", "property": "api-key",
		}},
		map[string]any{"secretKey": "tax_rate_id", "remoteRef": map[string]any{
			"key": "apps/business-site/stripe-test", "property": "tax-rate-id",
		}},
	}
	wantTarget := map[string]string{
		"company-stripe-test.json": `{{ dict "apiKey" .api_key "taxRate" .tax_rate_id | mustToJson }}`,
	}
	if store != "openbao" || refresh != "CreatedOnce" || !immutable || owner != "Owner" ||
		!reflect.DeepEqual(data, wantData) || !reflect.DeepEqual(target, wantTarget) {
		t.Fatal("the check must use just the two declared sandbox inputs in an immutable projection")
	}
}

func TestCompanyStripeProbeReportsOnlyCompleteKnownVerdicts(t *testing.T) {
	const prefix = "could not verify company Stripe Test mode: "
	const expected = "test tax rate unavailable or unsuitable"
	for _, test := range []struct {
		provider, output, detail string
	}{
		{"company-stripe-test", prefix + expected + "\n", expected},
		{"company-stripe-test", prefix + "credential projection unavailable\n", "credential projection unavailable"},
		{"company-stripe-test", prefix + "restricted test key rejected\n", "restricted test key rejected"},
		{"company-stripe-test", prefix + expected + "\nprivate fixture diagnostic\n", ""},
		{"company-stripe-test", prefix + "unknown private fixture diagnostic", ""},
		{"google", prefix + expected, ""},
	} {
		err := providerFailureMessage(test.provider, test.output)
		want := errProviderCheckFailed.Error()
		if test.detail != "" {
			want += ": " + test.detail
		}
		if !errors.Is(err, errProviderCheckFailed) || err.Error() != want {
			t.Fatal("the verifier forwarded an unexpected diagnostic")
		}
	}
}
