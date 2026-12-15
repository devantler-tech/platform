package main

import "testing"

func TestCorootApplicationCutoverServicePreservesItsReadyPeerRoute(t *testing.T) {
	record := corootApplicationCutoverPlanFixture(t)
	id := record.Stage.Before.Service
	selector := object{"app.kubernetes.io/name": "coroot"}
	controller := object{"spec": object{"selector": object{"matchLabels": selector}}}
	for _, trial := range []struct {
		field string
		value any
		want  bool
	}{
		{field: "internalTrafficPolicy", value: "Cluster", want: true},
		{field: "internalTrafficPolicy", value: "Local"},
		{field: "publishNotReadyAddresses", value: true},
		{field: "trafficDistribution", value: "PreferSameNode"},
		{field: "type", value: "ExternalName"},
		{field: "selector", value: object{"app.kubernetes.io/name": "other"}},
	} {
		t.Run(trial.field, func(t *testing.T) {
			service := object{"apiVersion": "v1", "kind": "Service",
				"metadata": object{"name": id.Name, "namespace": id.Namespace, "uid": id.UID, "resourceVersion": "1"},
				"spec":     object{"type": "ClusterIP", "selector": selector, "internalTrafficPolicy": "Cluster"}}
			valueObject(service, "spec")[trial.field] = trial.value
			if got := corootApplicationCutoverServiceMatches(service, controller, id); got != trial.want {
				t.Fatalf("changed service routing was qualified=%v, want %v", got, trial.want)
			}
		})
	}
}
