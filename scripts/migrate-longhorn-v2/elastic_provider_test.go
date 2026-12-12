package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestElasticProviderReadBindsNativeServerIdentity(t *testing.T) {
	node := object{"metadata": object{"name": "autoscale-cx43-a"}, "spec": object{"providerID": "hcloud://12"}}
	const native = `{"server":{"id":12,"name":"autoscale-cx43-a","status":"running","labels":{"hcloud/node-group":"autoscale-cx43"},"server_type":{"name":"cx43"},"protection":{"delete":true,"rebuild":true},"volumes":[]}}`
	for _, trial := range []struct {
		name, body string
		status     int
		ok         bool
	}{
		{"native binding", native, http.StatusOK, true},
		{"foreign id", strings.Replace(native, `"id":12`, `"id":13`, 1), http.StatusOK, false},
		{"foreign name", strings.Replace(native, "autoscale-cx43-a", "autoscale-cx43-b", 1), http.StatusOK, false},
		{"repeated protection field", strings.Replace(native, `"delete":true`, `"delete":false,"delete":true`, 1), http.StatusOK, false},
		{"redirect", native, http.StatusFound, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			transport := openBaoProviderTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.String() != "https://api.hetzner.cloud/v1/servers/12" ||
					req.Header.Get("Authorization") != "Bearer fixture" {
					return nil, errors.New("request left the exact native read scope")
				}
				return &http.Response{StatusCode: trial.status, Body: io.NopCloser(strings.NewReader(trial.body)),
					Header: http.Header{"Location": []string{"https://example.test/forbidden"}}}, nil
			})
			provider, err := readElasticProviderServers(t.Context(), transport, "fixture", []object{node})
			if (err == nil) != trial.ok {
				t.Fatalf("provider read succeeded = %t, want %t", err == nil, trial.ok)
			}
			if trial.ok && (len(provider) != 1 || !elasticProviderFenced(provider[0], "autoscale-cx43", "cx43")) {
				t.Fatal("provider protections and empty volume list were not preserved")
			}
		})
	}
}

func TestElasticProviderReadRejectsDuplicateOrUnverifiedRosterBeforeRequests(t *testing.T) {
	node := object{"metadata": object{"name": "autoscale-cx43-a"}, "spec": object{"providerID": "hcloud://12"}}
	foreign := object{"metadata": object{"name": "autoscale-cx43-b"}, "spec": object{"providerID": "hcloud://12/foreign"}}
	transport := openBaoProviderTransport(func(*http.Request) (*http.Response, error) {
		t.Error("an invalid roster reached the provider")
		return nil, errors.New("unexpected request")
	})
	for _, roster := range [][]object{nil, {node, node}, {node, foreign}} {
		if _, err := readElasticProviderServers(context.Background(), transport, "fixture", roster); err == nil {
			t.Fatal("incomplete or conflicting provider roster was accepted")
		}
	}
}
