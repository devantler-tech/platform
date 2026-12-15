package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
)

func TestVerifyEmpty(t *testing.T) {
	const empty = `{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadataList","metadata":{"resourceVersion":"123"},"items":[]}`
	for _, test := range []struct {
		name      string
		reply     string
		status    int
		wantError string
	}{
		{name: "empty", reply: empty, status: http.StatusOK},
		{name: "object remains", reply: strings.Replace(empty, `"items":[]`, `"items":[{"metadata":{"namespace":"tenant","name":"old"}}]`, 1), status: http.StatusOK, wantError: "still holds objects"},
		{name: "incomplete page", reply: strings.Replace(empty, `"resourceVersion":"123"`, `"resourceVersion":"123","continue":"next"`, 1), status: http.StatusOK, wantError: "incomplete"},
		{name: "missing snapshot version", reply: strings.Replace(empty, `{"resourceVersion":"123"}`, "{}", 1), status: http.StatusOK, wantError: "incomplete"},
		{name: "forbidden", reply: `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`, status: http.StatusForbidden, wantError: "list retired Terraform metadata"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.Method != http.MethodGet ||
					request.URL.Path != "/apis/infra.contrib.fluxcd.io/v1alpha2/terraforms" ||
					request.URL.RawQuery != "limit=1" ||
					!strings.Contains(request.Header.Get("Accept"), "as=PartialObjectMetadataList") {
					t.Errorf("unexpected inventory request: %s %s", request.Method, request.URL)
				}
				writer.Header().Set("Content-Type", "application/json")
				writer.WriteHeader(test.status)
				if _, err := io.WriteString(writer, test.reply); err != nil {
					t.Errorf("write inventory response: %v", err)
				}
			}))
			defer server.Close()
			client, err := metadata.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			err = verifyEmpty(t.Context(), client)
			if test.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("want error containing %q, got %v", test.wantError, err)
			}
		})
	}
}
