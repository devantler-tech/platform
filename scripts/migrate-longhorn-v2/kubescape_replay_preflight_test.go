package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestKubescapeReplayScopeRejectsAbandonedStorageAndAdmission(t *testing.T) {
	ns := kubescapeReplayPrefix + kubescapeReplayTestRun
	for _, test := range []struct {
		name, kind string
		item       object
		want       bool
	}{
		{name: "clean", want: true},
		{name: "a different product's policy", kind: "validatingadmissionpolicies.admissionregistration.k8s.io",
			item: rustFSObject(benchmarkAdmissionAPI, "ValidatingAdmissionPolicy", "", "other-product", 51, nil, nil), want: true},
		{name: "retained backing PV", kind: "persistentvolumes", item: rustFSObject("v1", "PersistentVolume", "", "old-scratch", 52,
			object{"claimRef": object{"namespace": ns}}, nil)},
		{name: "unowned but named modifier", kind: "configmaps",
			item: rustFSObject("v1", "ConfigMap", "velero", ns+"-modifiers", 53, nil, nil)},
		{name: "interrupted journal before any assets", kind: "configmaps",
			item: rustFSObject("v1", "ConfigMap", kubescapeReplayJournalNamespace, kubescapeReplayJournalPrefix+kubescapeReplayTestRun, 55, nil, nil)},
		{name: "abandoned admission binding", kind: "validatingadmissionpolicybindings.admissionregistration.k8s.io",
			item: rustFSObject(benchmarkAdmissionAPI, "ValidatingAdmissionPolicyBinding", "", "dangling-binding", 54, object{"policyName": ns}, nil)},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if len(input) != 0 || program != "kubectl" || len(args) < 4 || args[2] != "get" {
					return nil, errors.New("unexpected command during read-only qualification")
				}
				items := []any{}
				if args[3] == test.kind && (test.kind != "configmaps" || args[len(args)-1] == "--namespace="+text(test.item, "metadata", "namespace")) {
					items = append(items, test.item)
				}
				return json.Marshal(object{"items": items})
			}}
			if got := c.verifyKubescapeReplayScopeClear(t.Context()) == nil; got != test.want {
				t.Fatalf("scope admitted = %t, want %t", got, test.want)
			}
		})
	}
}

func TestKubescapeReplayPreflightRejectsUnboundRequestBeforeAnyIO(t *testing.T) {
	c := client{context: "admin@prod", run: func(context.Context, []byte, string, ...string) ([]byte, error) {
		t.Error("unbound request reached the production reader")
		return nil, errors.New("unexpected external command")
	}}
	req := kubescapeReplayRequest{
		Run: kubescapeReplayTestRun, Source: strings.Repeat("a", 40), PlatformDigest: "sha256:" + strings.Repeat("b", 64),
		Confirmation: "unbound",
	}
	if _, err := prepareKubescapeReplay(t.Context(), c, req); err == nil {
		t.Fatal("an unbound attempt produced a recovery plan")
	}
}
