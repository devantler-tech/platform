package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestGrantRequiresMatchingReadyAndVerifiedRelease(t *testing.T) {
	tests := []struct {
		name        string
		change      func(*clusterFixture)
		wantCreated bool
		wantError   bool
	}{
		{name: "expected release", wantCreated: true},
		{name: "different manifest", change: func(c *clusterFixture) {
			c.source = strings.ReplaceAll(c.source, c.release.revision, "3.72.1@sha256:"+strings.Repeat("a", 64))
		}, wantError: true},
		{name: "signature from older generation", change: func(c *clusterFixture) {
			c.source = strings.Replace(c.source, `"type":"SourceVerified","observedGeneration":2`, `"type":"SourceVerified","observedGeneration":1`, 1)
		}, wantError: true},
		{name: "reconciliation still applying", change: func(c *clusterFixture) {
			c.kustomization = strings.Replace(c.kustomization, `"type":"Healthy"`, `"type":"Reconciling"`, 1)
		}, wantError: true},
		{name: "deployment partly unavailable", change: func(c *clusterFixture) {
			c.deployment = strings.Replace(c.deployment, `"availableReplicas":2`, `"availableReplicas":1`, 1)
		}, wantError: true},
		{name: "unexpected image", change: func(c *clusterFixture) {
			c.deployment = strings.ReplaceAll(c.deployment, c.release.image, "ghcr.io/devantler-tech/business-site@sha256:"+strings.Repeat("c", 64))
		}, wantError: true},
		{name: "no release reviewed", change: func(c *clusterFixture) {
			c.release = release{}
		}, wantError: true},
		{name: "existing Job cannot be replaced", change: func(c *clusterFixture) {
			c.createErr = errors.New("already exists")
		}, wantCreated: true, wantError: true},
		{name: "replacement Job cannot satisfy the wait", change: func(c *clusterFixture) {
			c.completedJob = strings.Replace(c.completedJob, "original-uid", "replacement-uid", 1)
		}, wantCreated: true, wantError: true},
		{name: "failed Job cannot satisfy the wait", change: func(c *clusterFixture) {
			c.completedJob = strings.Replace(c.completedJob, "Complete", "Failed", 1)
		}, wantCreated: true, wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newClusterFixture(t)
			if tt.change != nil {
				tt.change(c)
			}
			err := grant(context.Background(), c.run, c.release.revision, "1234")
			if (err != nil) != tt.wantError || c.created != tt.wantCreated {
				t.Fatalf("grant error = %v, job created = %t", err, c.created)
			}
			if c.created {
				for _, field := range []string{"name: business-site-company-grant-1234", c.release.image,
					"automountServiceAccountToken: false", "ttlSecondsAfterFinished: 180", "--grant-company-workspace",
					"business-site-portal-db-migration", "/run/portal-migration/database-url"} {
					if !strings.Contains(c.jobManifest, field) {
						t.Errorf("missing %q in Job", field)
					}
				}
			}
		})
	}
}

type clusterFixture struct {
	release                  release
	source, kustomization    string
	deployment, completedJob string
	createErr                error
	created                  bool
	jobManifest              string
}

func newClusterFixture(t *testing.T) *clusterFixture {
	t.Helper()
	image, err := grantJobImage()
	if err != nil {
		t.Fatal(err)
	}
	build := release{
		revision: "3.72.0@sha256:" + strings.Repeat("a", 64),
		image:    image,
	}
	return &clusterFixture{
		release: build,
		source: fmt.Sprintf(`{"metadata":{"generation":2},"spec":{"url":"oci://ghcr.io/devantler-tech/business-site/manifests","verify":{"provider":"cosign"}},
			"status":{"observedGeneration":2,"artifact":{"revision":%q},"conditions":[
			{"type":"Ready","observedGeneration":2,"status":"True"},{"type":"SourceVerified","observedGeneration":2,"status":"True"}]}}`, build.revision),
		kustomization: fmt.Sprintf(`{"metadata":{"generation":1},"spec":{"sourceRef":{"kind":"OCIRepository","name":"business-site"}},
			"status":{"observedGeneration":1,"lastAppliedRevision":%q,"conditions":[
			{"type":"Ready","observedGeneration":1,"status":"True"},{"type":"Healthy","observedGeneration":1,"status":"True"}]}}`, build.revision),
		deployment: fmt.Sprintf(`{"metadata":{"generation":3},"spec":{"replicas":2,
			"template":{"spec":{"containers":[{"name":"business-site","image":%q}]}}},
			"status":{"observedGeneration":3,"replicas":2,"updatedReplicas":2,"readyReplicas":2,"availableReplicas":2}}`, build.image),
		completedJob: `{"metadata":{"uid":"original-uid"},"status":{"succeeded":1,"conditions":[{"type":"Complete","status":"True"}]}}`,
	}
}

func (c *clusterFixture) run(_ context.Context, manifest string, args ...string) ([]byte, error) {
	switch strings.Join(args, " ") {
	case "get ocirepository business-site -o json":
		return []byte(c.source), nil
	case "get kustomization business-site -o json":
		return []byte(c.kustomization), nil
	case "get deployment business-site -o json":
		return []byte(c.deployment), nil
	case "create -f - -o json":
		c.created = true
		c.jobManifest = manifest
		return []byte(`{"metadata":{"uid":"original-uid"}}`), c.createErr
	case "get job business-site-company-grant-1234 -o json":
		return []byte(c.completedJob), nil
	default:
		return nil, fmt.Errorf("unexpected kubectl call %q", args)
	}
}
