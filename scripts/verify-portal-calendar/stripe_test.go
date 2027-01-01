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

func TestCompanyStripeProbesShareOnlyTheTestKeyAndHaveTimeToFinish(t *testing.T) {
	pace, err := selectProviderCheck("company-stripe-pace", "")
	if err != nil {
		t.Fatal(err)
	}
	pages, err := selectProviderCheck("company-stripe-checkout", "")
	if err != nil {
		t.Fatal(err)
	}
	company, err := selectProviderCheck("company-stripe-test", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []providerCheck{pace, pages} {
		if check.projection != company.projection || check.policyName() != company.policyName() {
			t.Fatalf("%s must use the credential and network policy of the company check", check.provider)
		}
	}
	for _, trial := range []struct {
		check   providerCheck
		seconds int64
	}{{pace, 420}, {pages, 240}, {company, 240}} {
		resources, err := decodeResources("company-stripe-test-check-108", trial.check)
		if err != nil {
			t.Fatal(err)
		}
		if deadline, _, err := unstructured.NestedInt64(resources[0].Object, "spec", "activeDeadlineSeconds"); err != nil || deadline != trial.seconds {
			t.Errorf("%s may run for %d seconds, want %d: %v", trial.check.provider, deadline, trial.seconds, err)
		}
	}
}

func TestCompanyStripePaceProbeNamesTheStepAndNothingElse(t *testing.T) {
	const prefix = "could not verify Pace renewals in company Stripe Test mode: "
	const firstMonth = "everything else passed, but Pace cannot start in the month after the order"
	for output, detail := range map[string]string{
		prefix + "credential projection unavailable\n":                                             "credential projection unavailable",
		prefix + firstMonth + "\n":                                                                 firstMonth,
		prefix + "test clock: the key is not permitted: private fixture text\n":                    "test clock: the key is not permitted",
		prefix + "first renewal: private fixture text\n":                                           "first renewal",
		prefix + "cleanup: private fixture text\n":                                                 "cleanup",
		prefix + firstMonth + "\ncleanup: private fixture text\n":                                  firstMonth + "; the test clock could not be deleted",
		prefix + "ending: private fixture text\ncleanup: the key is not permitted: private text\n": "ending; the test clock could not be deleted",
		prefix + "second renewal: private fixture text\nprivate fixture output\n":                  "",
		prefix + "private fixture step: private fixture text\n":                                    "",
		"private fixture text: test clock: the key is not permitted\n":                             "",
	} {
		want := errProviderCheckFailed.Error()
		if detail != "" {
			want += ": " + detail
		}
		if err := providerFailureMessage("company-stripe-pace", output); !errors.Is(err, errProviderCheckFailed) || err.Error() != want {
			t.Errorf("verdict %q, want %q", err, want)
		}
	}
}

func TestCompanyStripePaymentPageProbeNamesEachPageAndNothingElse(t *testing.T) {
	const prefix = "could not verify payment pages in company Stripe Test mode: "
	const refused = "private payment: create: the key is not permitted (HTTP 403)"
	const customer = "EU company customer: the key is not permitted (HTTP 401)"
	const amount = "Slow Pace subscription: read: unexpected monthly amount"
	for output, detail := range map[string]string{
		prefix + "credential projection unavailable\n":                         "credential projection unavailable",
		prefix + "restricted test key rejected\n":                              "restricted test key rejected",
		prefix + "tax rate: Stripe request or reply failed\n":                  "tax rate: Stripe request or reply failed",
		prefix + refused + "\n" + customer + "\n" + amount + "\n":              refused + "; " + customer + "; " + amount,
		prefix + refused + "\ncontext deadline exceeded\n":                     refused + "; the check ran out of time",
		prefix + "app with add-ons payment: close: Stripe returned HTTP 500\n": "app with add-ons payment: close: Stripe returned HTTP 500",
		prefix + refused + "\nprivate fixture output\n":                        "",
		prefix + refused + ": private fixture text\n":                          "",
		prefix + "context deadline exceeded\n" + refused + "\n":                "",
		prefix + "private fixture step: the key is not permitted (HTTP 403)\n": "",
		"private fixture text: " + refused + "\n":                              "",
	} {
		want := errProviderCheckFailed.Error()
		if detail != "" {
			want += ": " + detail
		}
		if err := providerFailureMessage("company-stripe-checkout", output); !errors.Is(err, errProviderCheckFailed) || err.Error() != want {
			t.Errorf("verdict %q, want %q", err, want)
		}
	}
}
