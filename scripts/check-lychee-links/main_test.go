package main

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestAvailability(t *testing.T) {
	tests := []struct {
		name        string
		link        string
		details     string
		code        int
		timeout     bool
		wantWarning bool
	}{
		{name: "rate limited", link: "https://docs.cilium.io/guide", code: 429, wantWarning: true},
		{name: "upstream timeout", link: "https://example.com/guide", code: 408, wantWarning: true},
		{name: "server error", link: "https://github.com/example/project/pull/1", code: 500, wantWarning: true},
		{name: "bad gateway", link: "https://example.com/guide", code: 502, wantWarning: true},
		{name: "unavailable", link: "https://example.com/guide", code: 503, wantWarning: true},
		{name: "gateway timeout", link: "https://example.com/guide", code: 504, wantWarning: true},
		{name: "request timed out", link: "https://example.com/slow", details: "Request timed out", timeout: true, wantWarning: true},
		{name: "connection refused", link: "https://example.com/guide", details: "Connection refused - server may be down or port blocked", wantWarning: true},
		{name: "Kubernetes connection failure", link: "https://kubernetes.io/docs/", details: "Connection failed. Check network connectivity and firewall settings", wantWarning: true},
		{name: "Flux connection failure", link: "https://fluxcd.io/flux/", details: "Connection failed. Check network connectivity and firewall settings", wantWarning: true},
		{name: "unknown host connection failure", link: "https://fluxcd.io.example.com/", details: "Connection failed. Check network connectivity and firewall settings"},
		{name: "certificate error", link: "https://fluxcd.io/flux/", details: "Invalid certificate"},
		{name: "forbidden", link: "https://example.com/internal", code: 403},
		{name: "not found", link: "https://example.com/missing", code: 404},
		{name: "gone", link: "https://example.com/removed", code: 410},
		{name: "404 in timeout map", link: "https://example.com/missing", code: 404, timeout: true, details: "Request timed out"},
		{name: "invalid fragment", link: "file:///README.md#removed-heading", details: "Invalid fragment"},
		{name: "malformed URL", link: "https://%", code: 503},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			link := result{URL: tt.link}
			link.Status.Code = tt.code
			link.Status.Details = tt.details
			if got := availability(link, tt.timeout); got != tt.wantWarning {
				t.Fatalf("availability = %v, want %v", got, tt.wantWarning)
			}
		})
	}
}

func TestClassify(t *testing.T) {
	data := []byte(`{
		"errors":2,"timeouts":1,
		"error_map":{"README.md":[
			{"url":"https://example.com/","status":{"text":"Service unavailable","code":503}},
			{"url":"https://example.com/missing","status":{"text":"Not found","code":404}}]},
		"timeout_map":{"README.md":[
			{"url":"https://example.com/slow","status":{"text":"Timeout","details":"Request timed out"}}]}
	}`)
	var out bytes.Buffer
	blocking, err := classify(&out, data, false)
	if err != nil || blocking != 1 {
		t.Fatalf("classify returned %d, %v; want one blocking link", blocking, err)
	}
	if strings.Count(out.String(), "Availability ") != 2 || !strings.Contains(out.String(), "Errors..........1\n") {
		t.Fatalf("missing availability or failure counts: %s", &out)
	}
}

func TestClassifyRefusesIncompleteReport(t *testing.T) {
	for _, data := range []string{
		`{}`,
		`{"errors":1,"timeouts":0,"error_map":{},"timeout_map":{}}`,
		`{"errors":0,"timeouts":0,"error_map":{},"timeout_map":{}} {}`,
		`{"errors":0,"timeouts":0,"error_map":{},"timeout_map":{}}`,
	} {
		if _, err := classify(io.Discard, []byte(data), false); err == nil {
			t.Errorf("accepted incomplete report %s", data)
		}
	}
}

func TestClassifyReturnsWriteFailure(t *testing.T) {
	tests := []struct {
		name       string
		data       string
		scanPassed bool
	}{
		{
			name:       "summary",
			data:       `{"errors":0,"timeouts":0,"error_map":{},"timeout_map":{}}`,
			scanPassed: true,
		},
		{
			name: "availability warning",
			data: `{"errors":1,"timeouts":0,"error_map":{"README.md":[
				{"url":"https://example.com/","status":{"text":"Service unavailable","code":503}}
			]},"timeout_map":{}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader, writer := io.Pipe()
			if err := reader.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := classify(writer, []byte(tt.data), tt.scanPassed); !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("classify returned %v, want a closed-pipe error", err)
			}
		})
	}
}
