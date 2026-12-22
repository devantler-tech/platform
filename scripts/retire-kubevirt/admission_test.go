package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestPlanAdmission(t *testing.T) {
	tests := []struct {
		name       string
		change     func(items []unstructured.Unstructured) []unstructured.Unstructured
		want       []string
		unexpected string
	}{
		{
			name: "bindings precede policies",
			want: []string{"kubevirt-node-restriction-binding", retiredAdmissionPolicy},
		},
		{
			name: "retry after the binding was removed",
			change: func(items []unstructured.Unstructured) []unstructured.Unstructured {
				return items[1:]
			},
			want: []string{retiredAdmissionPolicy},
		},
		{
			name: "policy no longer limited to the retired identity",
			change: func(items []unstructured.Unstructured) []unstructured.Unstructured {
				unstructured.RemoveNestedField(items[1].Object, "spec", "matchConditions")
				return items
			},
			unexpected: retiredAdmissionPolicy,
		},
		{
			name: "independent binding still references the policy",
			change: func(items []unstructured.Unstructured) []unstructured.Unstructured {
				binding := items[0].DeepCopy()
				binding.SetName("independent-binding")
				binding.SetLabels(nil)
				binding.SetAnnotations(nil)
				return append(items, *binding)
			},
			unexpected: "independent-binding",
		},
		{
			name: "binding has a retention finalizer",
			change: func(items []unstructured.Unstructured) []unstructured.Unstructured {
				items[0].SetFinalizers([]string{"example.com/retention"})
				return items
			},
			unexpected: "kubevirt-node-restriction-binding",
		},
	}

	fixture, err := os.ReadFile("testdata/kubevirt-admission-v1.8.0.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var items []unstructured.Unstructured
			if err := json.Unmarshal(fixture, &items); err != nil {
				t.Fatal(err)
			}
			if tt.change != nil {
				items = tt.change(items)
			}
			client := admissionTestClient(t, items)
			result, err := planAdmission(context.Background(), client)
			if tt.unexpected != "" {
				if err == nil || !strings.Contains(err.Error(), "unexpected ") || !strings.Contains(err.Error(), tt.unexpected) {
					t.Fatalf("expected rejection of %q, got %v", tt.unexpected, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, item := range result {
				names = append(names, item.object.GetName())
			}
			if !slices.Equal(names, tt.want) {
				t.Errorf("planned %v, want %v", names, tt.want)
			}
		})
	}
}

func admissionTestClient(t *testing.T, items []unstructured.Unstructured) dynamic.Interface {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var kind string
		switch request.URL.Path {
		case "/apis/admissionregistration.k8s.io/v1/validatingadmissionpolicies":
			kind = "ValidatingAdmissionPolicy"
		case "/apis/admissionregistration.k8s.io/v1/validatingadmissionpolicybindings":
			kind = "ValidatingAdmissionPolicyBinding"
		}
		if request.Method != http.MethodGet || kind == "" {
			t.Errorf("unexpected request %s %s", request.Method, request.URL.Path)
			http.NotFound(writer, request)
			return
		}
		result := unstructured.UnstructuredList{}
		result.SetAPIVersion("admissionregistration.k8s.io/v1")
		result.SetKind(kind + "List")
		for _, item := range items {
			if item.GetKind() == kind {
				result.Items = append(result.Items, item)
			}
		}
		writer.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(writer).Encode(&result); err != nil {
			t.Errorf("encode admission inventory: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return client
}
