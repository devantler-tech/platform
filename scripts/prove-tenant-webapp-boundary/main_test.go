package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

const policyRefusal = `admission webhook "vpol.validate.kyverno.svc-fail" denied the request: Policy restrict-tenant-webapps failed: `

// The fake API server answers like production; each case breaks one answer.
func TestProve(t *testing.T) {
	const own = "/apis/kro.run/v1alpha1/namespaces/" + tenant + "/webapps"
	target := metav1.Status{Code: http.StatusBadRequest, Message: policyRefusal + policyMessages[0] + " as the workload target"}
	unauthorized := metav1.Status{
		Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden,
		Message: `webapps.kro.run is forbidden: User "x" cannot create resource "webapps" in API group "kro.run"`,
	}
	for name, test := range map[string]struct {
		key     string
		answer  metav1.Status
		allowed string
		want    string
	}{
		"every refusal holds":            {},
		"own change refused":             {key: "own change", answer: target, want: "cannot change its own WebApp"},
		"retarget accepted":              {key: "retarget", want: "accepted it"},
		"foreign target accepted":        {key: "foreign target", want: "accepted it"},
		"missing target accepted":        {key: "missing target", want: "accepted it"},
		"foreign namespace accepted":     {key: "foreign namespace", want: "accepted it"},
		"refused by the schema instead":  {key: "missing target", answer: metav1.Status{Code: 422, Message: "spec.name: Required value"}, want: "another reason"},
		"namespace refused by admission": {key: "foreign namespace", answer: metav1.Status{Code: 403, Reason: metav1.StatusReasonForbidden, Message: policyRefusal}, want: "another reason"},
		"broader right":                  {allowed: "secrets", want: "the right to get secrets"},
	} {
		t.Run(name, func(t *testing.T) {
			answers := map[string]metav1.Status{
				"own change": {}, "retarget": target, "foreign target": target, "missing target": target, "foreign namespace": unauthorized,
			}
			if test.key != "" {
				answers[test.key] = test.answer
			}
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				raw, err := io.ReadAll(request.Body)
				if err != nil {
					t.Error(err)
				}
				body := string(raw)
				if got := request.Header.Get("Impersonate-User"); got != "system:serviceaccount:"+tenant+":"+tenant {
					t.Errorf("request sent as %q", got)
				}
				writer.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(request.URL.Path, "/selfsubjectaccessreviews") {
					review := map[string]any{}
					if err := json.Unmarshal(raw, &review); err != nil {
						t.Error(err)
					}
					attributes := review["spec"].(map[string]any)["resourceAttributes"].(map[string]any)
					review["status"] = map[string]any{"allowed": attributes["resource"] == test.allowed ||
						attributes["resource"] == "webapps" && attributes["namespace"] == tenant && attributes["subresource"] == ""}
					_ = json.NewEncoder(writer).Encode(review)
					return
				}
				if request.URL.Query().Get("dryRun") != metav1.DryRunAll {
					t.Errorf("%s %s would change production", request.Method, request.URL)
				}
				key := "foreign namespace"
				switch {
				case request.Method == http.MethodPatch && strings.Contains(body, `"spec"`):
					key = "retarget"
				case request.Method == http.MethodPatch:
					key = "own change"
				case request.URL.Path == own && strings.Contains(body, `"name":"`+foreign+`"`):
					key = "foreign target"
				case request.URL.Path == own:
					key = "missing target"
				}
				if answer := answers[key]; answer.Code != 0 {
					answer.TypeMeta, answer.Status = metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, metav1.StatusFailure
					writer.WriteHeader(int(answer.Code))
					_ = json.NewEncoder(writer).Encode(answer)
					return
				}
				_, _ = io.WriteString(writer, `{"apiVersion":"kro.run/v1alpha1","kind":"WebApp","metadata":{"name":"accepted"}}`)
			}))
			defer server.Close()
			err := prove(t.Context(), &rest.Config{Host: server.URL})
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("prove returned %v, want %q", err, test.want)
			}
		})
	}
}
