package main

import "testing"

func TestRustFSServiceFenceAcceptsOnlyTheOwnedSelector(t *testing.T) {
	tests := []struct {
		name        string
		change      func(object, rustFSCopyRecord)
		wantPaused  bool
		wantRefusal bool
	}{
		{name: "the normal Helm selector"},
		{name: "the owned hold", wantPaused: true, change: func(service object, r rustFSCopyRecord) {
			valueObject(service, "metadata", "annotations")[rustFSServiceHold] = r.Run + ":" + r.Source
			valueObject(service, "spec", "selector")[rustFSServiceHold] = r.Run
		}},
		{name: "a different Service UID", wantRefusal: true, change: func(service object, _ rustFSCopyRecord) {
			valueObject(service, "metadata")["uid"] = rustFSFixtureUID(30)
		}},
		{name: "a foreign hold", wantRefusal: true, change: func(service object, r rustFSCopyRecord) {
			valueObject(service, "metadata", "annotations")[rustFSServiceHold] = "different"
			valueObject(service, "spec", "selector")[rustFSServiceHold] = r.Run
		}},
		{name: "a changed selector", wantRefusal: true, change: func(service object, _ rustFSCopyRecord) {
			valueObject(service, "spec", "selector")["app"] = "different"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, r := rustFSActivationFixture(t)
			service := rustFSObject("v1", "Service", rustFSNamespace, rustFSWorkload, 29,
				object{"type": "ClusterIP", "clusterIP": "10.96.0.10", "selector": rustFSServiceTarget()}, nil)
			valueObject(service, "metadata")["annotations"] = object{
				"meta.helm.sh/release-name": rustFSRelease, "meta.helm.sh/release-namespace": rustFSNamespace,
			}
			if tt.change != nil {
				tt.change(service, r)
			}
			paused, err := rustFSServiceFenceState(service, r.Service, r.Run, r.Source)
			if paused != tt.wantPaused || (err != nil) != tt.wantRefusal {
				t.Fatalf("unexpected hold state: paused=%t error=%v", paused, err)
			}
		})
	}
}
