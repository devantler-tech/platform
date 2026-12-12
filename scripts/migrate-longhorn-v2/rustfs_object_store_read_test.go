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

func TestRustFSObjectWitnessUsesTheAuthenticatedSample(t *testing.T) {
	const (
		listBuckets = "<ListAllMyBucketsResult><Buckets><Bucket><Name>fixture-bucket</Name></Bucket></Buckets></ListAllMyBucketsResult>"
		listObjects = "<ListBucketResult><Name>fixture-bucket</Name><IsTruncated>false</IsTruncated><Contents><Key>object</Key><ETag>&quot;fixture-etag&quot;</ETag><Size>70000</Size></Contents></ListBucketResult>"
		rangeOK     = "bytes 0-65535/70000"
	)
	witness := func(chunk, contentRange string) (string, error) {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
				t.Error("object witness requires authenticated GET requests")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch r.URL.Path {
			case "/":
				w.Header().Set("Content-Type", "application/xml")
				_, _ = io.WriteString(w, listBuckets)
			case "/fixture-bucket":
				w.Header().Set("Content-Type", "application/xml")
				_, _ = io.WriteString(w, listObjects)
			case "/fixture-bucket/object":
				if r.Header.Get("Range") != "bytes=0-65535" || r.Header.Get("If-Match") != `"fixture-etag"` {
					t.Error("object witness lost its byte-range or ETag constraint")
				}
				w.Header().Set("Content-Length", "65536")
				w.Header().Set("Content-Range", contentRange)
				w.Header().Set("ETag", `"fixture-etag"`)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, strings.Repeat(chunk, 65536))
			default:
				t.Errorf("unexpected witness request: %s", r.URL)
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		defer server.Close()
		return sampleRustFSObjectStore(t.Context(), server.URL, aws.Credentials{AccessKeyID: "test-access", SecretAccessKey: "test-secret"})
	}

	first, err := witness("a", rangeOK)
	if err != nil || !retentionDigest.MatchString(first) {
		t.Fatalf("the authentic partial object was rejected: %v", err)
	}
	second, err := witness("b", rangeOK)
	if err != nil || !retentionDigest.MatchString(second) || first == second {
		t.Fatalf("changed sampled content did not change the witness: %v", err)
	}
	if _, err := witness("a", "bytes 0-65535/70001"); err == nil {
		t.Fatal("a mismatched object byte range was accepted")
	}
}
