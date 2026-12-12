package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestRustFSAuthenticatedReadAcceptsEmptyObjectListings(t *testing.T) {
	tests := []struct {
		name        string
		listBuckets string
		listStatus  int
		healthy     bool
	}{
		{"empty account", "<Buckets/>", http.StatusOK, true},
		{"empty bucket", "<Buckets><Bucket><Name>fixture-bucket</Name></Bucket></Buckets>", http.StatusOK, true},
		{"denied bucket read", "<Buckets><Bucket><Name>fixture-bucket</Name></Bucket></Buckets>", http.StatusForbidden, false},
	}
	for _, trial := range tests {
		t.Run(trial.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
					t.Error("object-store check used an unauthenticated or mutable request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				switch {
				case r.URL.Path == "/":
					_, _ = io.WriteString(w, "<ListAllMyBucketsResult>"+trial.listBuckets+"</ListAllMyBucketsResult>")
				case r.URL.Path == "/fixture-bucket" && r.URL.Query().Get("list-type") == "2":
					w.WriteHeader(trial.listStatus)
					_, _ = io.WriteString(w, "<ListBucketResult><Name>fixture-bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>")
				default:
					t.Errorf("unexpected object-store request: %s", r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			credentials := aws.Credentials{AccessKeyID: "fixture-access", SecretAccessKey: "fixture-secret"}
			err := checkRustFSObjectStore(t.Context(), server.URL, credentials)
			if (err == nil) != trial.healthy {
				t.Fatalf("authenticated read health = %v, want healthy %t", err, trial.healthy)
			}
			if _, err := sampleRustFSObjectStore(t.Context(), server.URL, credentials); err == nil {
				t.Fatal("an empty or denied listing cannot act as a data witness")
			}
		})
	}
}
