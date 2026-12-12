package main

import (
	"reflect"
	"testing"
)

func TestOpenBaoRequeueChangesOnlyControllerMetadata(t *testing.T) {
	record := openBaoPairRecord{Plan: openBaoPairPlanFixture(t)}
	record.Successors[0].UID = "9816993b-de0e-4e29-9853-efdd1aef7971"
	controller := record.Plan.Original.StatefulSet
	const key = "storage.platform.devantler.tech/openbao-rebind-data-claim"
	for _, tt := range []struct {
		name        string
		annotations object
		change      object
	}{
		{name: "preserve existing metadata", annotations: object{"operator.example/owned": "keep"},
			change: object{"op": "add", "path": "/metadata/annotations/storage.platform.devantler.tech~1openbao-rebind-data-claim", "value": record.Successors[0].UID}},
		{name: "create the annotation map",
			change: object{"op": "add", "path": "/metadata/annotations", "value": object{key: record.Successors[0].UID}}},
		{name: "resume already requeued", annotations: object{key: record.Successors[0].UID}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			metadata := object{"name": controller.Name, "namespace": controller.Namespace, "uid": controller.UID, "resourceVersion": "91"}
			if tt.annotations != nil {
				metadata["annotations"] = tt.annotations
			}
			set := object{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": metadata, "spec": object{"replicas": float64(3)}}
			change, err := openBaoReboundControllerPatch(set, record)
			if err != nil || !reflect.DeepEqual(change, tt.change) {
				t.Fatalf("unexpected controller patch: %v, %v", change, err)
			}
			metadata["uid"] = "407d6554-11b9-4c7a-9a7c-170c201095ae"
			if command, err := openBaoReboundControllerPatch(set, record); err == nil || command != nil {
				t.Fatal("a replacement StatefulSet was accepted")
			}
		})
	}
}
