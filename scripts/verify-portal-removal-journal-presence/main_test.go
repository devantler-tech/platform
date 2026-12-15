package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestObserveJournalCustody(t *testing.T) {
	const metadata = `{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadata","metadata":{"name":"portal-removal-fixture-journal-custody","namespace":"business-site","uid":"d4906a09-d2ed-48dd-80cf-8ae3b543529b","resourceVersion":"123"}}`
	const missing = `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404,"details":{"name":"portal-removal-fixture-journal-custody","kind":"secrets"},"message":"fixture-private-text"}`
	tests := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"present", http.StatusOK, metadata, nil},
		{"absent", http.StatusNotFound, missing, errMissing},
		{"wrong missing record", http.StatusNotFound, strings.Replace(missing, "portal-removal-fixture-journal-custody", "other", 1), errUnverified},
		{"forbidden", http.StatusForbidden, "fixture-private-text", errUnverified},
		{"unsupported representation", http.StatusNotAcceptable, "fixture-private-text", errUnverified},
		{"full object", http.StatusOK, `{"apiVersion":"v1","kind":"Secret","data":{"key":"fixture-private-text"}}`, errUnverified},
		{"metadata with payload", http.StatusOK, strings.TrimSuffix(metadata, "}") + `,"data":{"key":"fixture-private-text"}}`, errUnverified},
		{"wrong namespace", http.StatusOK, strings.Replace(metadata, "business-site", "other", 1), errUnverified},
		{"wrong name", http.StatusOK, strings.Replace(metadata, "portal-removal-fixture-journal-custody", "other", 1), errUnverified},
		{"terminating", http.StatusOK, strings.Replace(metadata, `"resourceVersion":"123"`, `"resourceVersion":"123","deletionTimestamp":"2026-01-01T00:00:00Z"`, 1), errUnverified},
		{"ambiguous identity", http.StatusOK, strings.Replace(metadata, `"namespace":"business-site"`, `"namespace":"other","namespace":"business-site"`, 1), errUnverified},
		{"trailing data", http.StatusOK, metadata + `{}`, errUnverified},
		{"oversized", http.StatusOK, metadata + strings.Repeat(" ", 1<<20), errUnverified},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet ||
					r.URL.RequestURI() != "/api/v1/namespaces/business-site/secrets/portal-removal-fixture-journal-custody" ||
					r.Header.Get("Accept") != "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1" {
					t.Error("observer did not request metadata for the exact target")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			err := observeJournalCustody(context.Background(), server.Client(), server.URL)
			if !errors.Is(err, tt.want) || (err != nil && strings.Contains(err.Error(), "fixture-private-text")) {
				t.Fatal("observer did not return the expected safe result")
			}
		})
	}
}

func TestObserveJournalCustodyDoesNotFollowRedirects(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("observer followed a redirect")
	}))
	defer destination.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()

	if err := observeJournalCustody(context.Background(), server.Client(), server.URL); !errors.Is(err, errUnverified) {
		t.Fatal("observer accepted a redirect")
	}
}
