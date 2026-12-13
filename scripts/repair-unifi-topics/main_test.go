package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"
)

func TestReadRepositoryPreservesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readRepository(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("readRepository returned %v, want context cancellation", err)
	}
}

func TestPlanRepair(t *testing.T) {
	tests := []struct {
		name   string
		change func(*repository)
		reject bool
		noop   bool
	}{
		{name: "known drift"},
		{
			name:   "already reconciled",
			change: func(r *repository) { r.Spec.ForProvider.Topics = slices.Clone(desired) },
			noop:   true,
		},
		{
			name:   "different GitHub target",
			change: func(r *repository) { r.Metadata.Annotations["crossplane.io/external-name"] = "other" },
			reject: true,
		},
		{
			name:   "unexpected topic",
			change: func(r *repository) { r.Spec.ForProvider.Topics = append(r.Spec.ForProvider.Topics, "site") },
			reject: true,
		},
		{
			name: "Flux still wants retired topic",
			change: func(r *repository) {
				r.Metadata.ManagedFields[0].FieldsV1.Spec.ForProvider.Topics["v:"+strconv.Quote(retired[0])] = json.RawMessage("{}")
			},
			reject: true,
		},
		{
			name: "retired topic has an unexpected owner",
			change: func(r *repository) {
				r.Metadata.ManagedFields[1].Manager = "other"
			},
			reject: true,
		},
		{
			name: "Flux declaration does not own all desired topics",
			change: func(r *repository) {
				delete(r.Metadata.ManagedFields[0].FieldsV1.Spec.ForProvider.Topics, "v:"+strconv.Quote(desired[0]))
			},
			reject: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testRepository()
			if tt.change != nil {
				tt.change(&r)
			}
			patch, err := planRepair(r)
			if tt.reject || tt.noop {
				if len(patch) != 0 || (err != nil) != tt.reject {
					t.Fatalf("unexpected result: patch=%v error=%v", patch, err)
				}
				return
			}
			if err != nil || len(patch) != 4 ||
				patch[0] != (operation{"test", "/metadata/uid", r.Metadata.UID}) ||
				patch[1] != (operation{"test", "/metadata/resourceVersion", r.Metadata.ResourceVersion}) ||
				patch[2].Op != "test" || patch[2].Path != topicPath ||
				patch[3].Op != "replace" || patch[3].Path != topicPath ||
				!slices.Equal(patch[2].Value.([]string), r.Spec.ForProvider.Topics) ||
				!slices.Equal(patch[3].Value.([]string), desired) {
				t.Fatalf("correction was not limited to the recorded topic set: patch=%v error=%v", patch, err)
			}
		})
	}
}

func testRepository() repository {
	var r repository
	r.APIVersion, r.Kind = repoAPI, "Repository"
	r.Metadata.UID, r.Metadata.ResourceVersion = "fixture-uid", "1234"
	r.Metadata.Namespace, r.Metadata.Name = namespace, repoName
	r.Metadata.Annotations = map[string]string{"crossplane.io/external-name": repoName}
	r.Spec.ManagementPolicies = []string{"Observe", "Create", "Update"}
	r.Spec.ForProvider.Name = repoName
	r.Spec.ForProvider.Topics = append(slices.Clone(desired), retired...)
	r.Metadata.ManagedFields = []managedFields{
		{Manager: "kustomize-controller", Operation: "Apply"},
		{Manager: "provider", Operation: "Update"},
	}
	for index, values := range [][]string{desired, retired} {
		fields := make(map[string]json.RawMessage, len(values))
		for _, topic := range values {
			fields["v:"+strconv.Quote(topic)] = json.RawMessage("{}")
		}
		r.Metadata.ManagedFields[index].FieldsV1.Spec.ForProvider.Topics = fields
	}
	return r
}
