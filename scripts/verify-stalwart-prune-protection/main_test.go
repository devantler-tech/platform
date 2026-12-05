package main

import (
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
)

const protectedMetadata = `{
  "apiVersion":"meta.k8s.io/v1",
  "kind":"PartialObjectMetadata",
  "metadata":{
    "name":"private-mail-settings",
    "namespace":"private-mail",
    "uid":"test-identity",
    "resourceVersion":"42",
    "annotations":{"kustomize.toolkit.fluxcd.io/prune":"disabled"},
    "labels":{
      "kustomize.toolkit.fluxcd.io/name":"apps",
      "kustomize.toolkit.fluxcd.io/namespace":"flux-system"
    }
  }
}`

func TestVerifyProtection(t *testing.T) {
	for _, test := range []struct {
		name      string
		body      string
		status    int
		confirmed bool
	}{
		{"protected Flux object", protectedMetadata, http.StatusOK, true},
		{"wrong identity", strings.Replace(protectedMetadata, "private-mail-settings", "other", 1), http.StatusOK, false},
		{"different Flux owner", strings.Replace(protectedMetadata, "\"apps\"", "\"infrastructure\"", 1), http.StatusOK, false},
		{"prune remains enabled", strings.Replace(protectedMetadata, "\"disabled\"", "\"enabled\"", 1), http.StatusOK, false},
		{"deletion started", strings.Replace(protectedMetadata, "\"resourceVersion\"", "\"deletionTimestamp\":\"2026-12-05T00:00:00Z\",\"resourceVersion\"", 1), http.StatusOK, false},
		{"full object body", strings.Replace(protectedMetadata, "\"metadata\":", "\"data\":{\"fixture\":\"must-not-be-emitted\"},\"metadata\":", 1), http.StatusOK, false},
		{"extra document", protectedMetadata + "{}", http.StatusOK, false},
		{"authorization rejected", protectedMetadata, http.StatusForbidden, false},
		{"redirect rejected", protectedMetadata, http.StatusTemporaryRedirect, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				if request.Method != http.MethodGet ||
					request.URL.RequestURI() != "/api/v1/namespaces/private-mail/secrets/private-mail-settings" {
					t.Errorf("unexpected request: %s %s", request.Method, request.URL.RequestURI())
					response.WriteHeader(http.StatusBadRequest)
					return
				}
				if got := request.Header.Get("Accept"); got != "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1" {
					t.Errorf("unexpected metadata negotiation: %q", got)
				}
				if test.status == http.StatusTemporaryRedirect {
					response.Header().Set("Location", "/different-resource")
				}
				response.Header().Set("Content-Type", "application/json")
				response.WriteHeader(test.status)
				_, _ = fmt.Fprint(response, test.body)
			}))
			defer server.Close()

			err := verifyProtection(t.Context(), server.Client(), server.URL)
			if (err == nil) != test.confirmed {
				t.Fatalf("confirmation = %t, want %t (error: %v)", err == nil, test.confirmed, err)
			}
			if err != nil && strings.Contains(err.Error(), "must-not-be-emitted") {
				t.Fatal("returned an error containing response data")
			}
		})
	}
}

func TestRunUsesProtectedContext(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("did not use the authenticated production context")
			response.WriteHeader(http.StatusUnauthorized)
			return
		}
		response.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(response, protectedMetadata)
	}))
	defer server.Close()

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	config := api.NewConfig()
	config.CurrentContext = "other"
	config.Clusters["production"] = &api.Cluster{Server: server.URL, CertificateAuthorityData: ca}
	config.Contexts["admin@prod"] = &api.Context{Cluster: "production", AuthInfo: "admin"}
	config.AuthInfos["admin"] = &api.AuthInfo{Token: "fixture"}
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*config, path); err != nil {
		t.Fatal(err)
	}
	if err := run(path); err != nil {
		t.Fatal(err)
	}
}
