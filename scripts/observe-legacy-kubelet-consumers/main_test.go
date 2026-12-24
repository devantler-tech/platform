package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const (
	serviceFixture  = `{"apiVersion":"v1","kind":"Service","metadata":{"name":"` + serviceName + `","namespace":"kube-system","uid":"original","resourceVersion":"31","labels":{"app.kubernetes.io/managed-by":"prometheus-operator","app.kubernetes.io/name":"kubelet"}},"spec":{"type":"ClusterIP","clusterIP":"None","ports":[{"port":10250}]}}`
	templateFixture = `{"apiVersion":"v1","kind":"PodTemplateList","metadata":{"resourceVersion":"49"},"items":[{"metadata":{"namespace":"fixture","name":"read","uid":"one","resourceVersion":"20"},"template":{"spec":{"containers":[{"name":"consumer","image":"fixture","args":["http://other-service:1010"]}]}}}]}`
	targetFixture   = `{"status":"success","data":{"activeTargets":[{"labels":{"job":"fixture"},"discoveredLabels":{"__meta_kubernetes_service_name":"other-service"},"scrapeUrl":"http://192.0.2.3:1010/metrics"}],"droppedTargets":[]}}`
	configFixture   = `{"status":"success","data":{"yaml":"global:\n  scrape_interval: 30s\nscrape_configs:\n- job_name: fixture\n  static_configs:\n  - targets: [other-service]\n"}}`
)

func TestObserveLegacyKubeletConsumers(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		response   string
		secondOnly bool
		want       report
		wantError  string
	}{
		{name: "complete", want: report{StoredTemplates: 1, ActiveScrapes: 1}},
		{name: "list revision changes without changing templates", path: templatePath, response: strings.Replace(templateFixture, `"49"`, `"55"`, 1), secondOnly: true, want: report{StoredTemplates: 1, ActiveScrapes: 1}},
		{name: "stored workload can consume service", path: templatePath, response: strings.Replace(templateFixture, "other-service", serviceName, 1), want: report{StoredTemplates: 1, MatchingTemplates: 1, ActiveScrapes: 1}},
		{name: "discovery references service by name despite direct IP scrape", path: targetsPath, response: strings.Replace(targetFixture, "other-service", serviceName, 1), want: report{StoredTemplates: 1, ActiveScrapes: 1, MatchingScrapes: 1}},
		{name: "configured scrape without matching active target", path: configPath, response: strings.Replace(configFixture, "other-service", serviceName, 1), want: report{StoredTemplates: 1, ActiveScrapes: 1, MetricsConfigReference: true}},
		{name: "target becomes active mid-observation", path: targetsPath, response: strings.Replace(targetFixture, "other-service", serviceName, 1), secondOnly: true, wantError: "evidence changed"},
		{name: "service UID changes", path: servicePath, response: strings.Replace(serviceFixture, "original", "replacement", 1), secondOnly: true, wantError: "evidence changed"},
		{name: "template content changes while counts agree", path: templatePath, response: strings.Replace(templateFixture, "other-service", "another-service", 1), secondOnly: true, wantError: "evidence changed"},
		{name: "active targets absent", path: targetsPath, response: `{"status":"success","data":{}}`, wantError: "target inventory"},
		{name: "targets request denied", path: targetsPath, wantError: "target inventory"},
		{name: "stored list truncated", path: templatePath, response: strings.Replace(templateFixture, `"resourceVersion":"49"`, `"resourceVersion":"49","continue":"another-page"`, 1), wantError: "template inventory"},
		{name: "ambiguous target result", path: targetsPath, response: `{"status":"success","status":"error","data":{"activeTargets":[]}}`, wantError: "target inventory"},
		{name: "malformed config response", path: configPath, response: `{"status":"success","data":{"yaml":"global: ["}}`, wantError: "configuration is incomplete"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixtures := map[string]string{servicePath: serviceFixture, templatePath: templateFixture, targetsPath: targetFixture, configPath: configFixture}
			calls := make(map[string]int)
			get := func(_ context.Context, path string) ([]byte, error) {
				raw, known := fixtures[path]
				if !known {
					t.Fatalf("unexpected production read path %q", path)
				}
				calls[path]++
				if path == tt.path && (!tt.secondOnly || calls[path] == 2) {
					if tt.response == "" {
						return nil, errors.New("simulated denied read")
					}
					raw = tt.response
				}
				return []byte(raw), nil
			}
			got, err := observe(context.Background(), get)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("wanted %q, got %v", tt.wantError, err)
				}
				if got != (report{}) {
					t.Fatal("failed observation published partial evidence")
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("wanted %+v, got %+v: %v", tt.want, got, err)
			}
			for path := range fixtures {
				if calls[path] != 2 {
					t.Fatalf("expected two quiet reads of %s, got %d", path, calls[path])
				}
			}
		})
	}
}
