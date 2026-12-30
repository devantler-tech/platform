package main

import (
	"strings"
	"testing"
)

func TestHostedDomainMustLeaveWithHosting(t *testing.T) {
	endedRecord := record(leaving, ended, "")
	const declaration = "{domain: bakery.example, service: web, port: 8080}"
	withDomain := strings.Replace(tenant, "spec: {name: harbour}", "spec: {name: harbour, hostedDomain: "+declaration+"}", 1)
	approvedNS := strings.Replace(namespace, "managed-by: ksail", "managed-by: ksail, platform.devantler.tech/hosted-domain: orchard.example", 1)
	const certificate = "apiVersion: cert-manager.io/v1\nkind: Certificate\nmetadata: {name: hosted-harbour, namespace: kube-system, labels: {platform.devantler.tech/hosted-project: harbour}}\n---\n"
	read := func(yaml, entries string) revision {
		t.Helper()
		r, err := readRevision([]byte(yaml), []byte(entries))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	base := read(withDomain+certificate+namespace, none)
	for _, test := range []struct {
		name, head, entries string
		allowed             bool
	}{
		{"active", withDomain + certificate + namespace, none, true},
		{"ended with data", tenant + offline + namespace, endedRecord, true},
		{"empty declaration left", strings.Replace(withDomain, declaration, "{}", 1) + offline + namespace, endedRecord, false},
		{"approval left", withDomain + offline + namespace, endedRecord, false},
		{"namespace approval left", tenant + approvedNS + strings.Replace(offline, leaving, staying, 1), record(staying, ended, ""), false},
		{"certificate left", tenant + certificate + offline + namespace, endedRecord, false},
		{"unregistered project", certificate + namespace, none, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := guard(base, read(test.head, test.entries), today)
			if test.allowed && err != nil || !test.allowed && (err == nil || !strings.Contains(err.Error(), "remove the hosted domain")) {
				t.Fatalf("got %v, want allowed=%t", err, test.allowed)
			}
		})
	}
}

func TestHostedDomainMustBePruned(t *testing.T) {
	for _, path := range []string{
		"/apis/gateway.networking.k8s.io/v1/namespaces/harbour/listenersets/hosted-domain",
		"/apis/gateway.networking.k8s.io/v1/namespaces/harbour/httproutes/hosted-domain",
		"/apis/gateway.networking.k8s.io/v1/namespaces/kube-system/httproutes/hosted-harbour",
		"/apis/gateway.networking.k8s.io/v1/namespaces/kube-system/referencegrants/hosted-harbour",
		"/apis/cert-manager.io/v1/namespaces/kube-system/certificates/hosted-harbour",
		"/apis/cert-manager.io/v1/namespaces/kube-system/issuers/hosted-harbour",
		"/apis/cilium.io/v2/namespaces/kube-system/ciliumnetworkpolicies/hosted-harbour",
		"/apis/cilium.io/v2/namespaces/cert-manager/ciliumnetworkpolicies/hosted-harbour",
		"/apis/batch/v1/namespaces/kube-system/cronjobs/hosted-harbour",
	} {
		t.Run(path, func(t *testing.T) {
			f := setup(t)
			f.put(strings.ReplaceAll(path, leaving, staying), nil)
			code := f.code()
			f.put(path, nil)
			f.refused("hosted domain still present", "delete", leaving, code)
			f.refused("hosted domain still present", "check", leaving, "2027-03-31")
		})
	}
	t.Run("namespace approval", func(t *testing.T) {
		f := setup(t)
		for _, domain := range []string{"", "bakery.example"} {
			f.put(core+"namespaces/harbour", map[string]any{"labels": map[string]any{
				"app.kubernetes.io/managed-by": "kro", "platform.devantler.tech/hosted-domain": domain,
			}})
			if domain == "" {
				f.must("list", leaving)
			} else {
				f.refused("approval still exists", "list", leaving)
			}
		}
	})
	t.Run("Cilium copy", func(t *testing.T) {
		f := setup(t)
		f.put(core+"namespaces/cilium-secrets/secrets/copy", map[string]any{"labels": map[string]any{
			"secretsync.cilium.io/owning-secret-namespace": "kube-system",
			"secretsync.cilium.io/owning-secret-name":      "hosted-harbour",
		}})
		f.refused("still has a copy in cilium-secrets", "check", leaving, "2027-03-31")
	})
}

func TestTheCertificateOfTheDomainGoesWithTheProject(t *testing.T) {
	const path = core + "namespaces/kube-system/secrets/hosted-"
	certificate := func(project string) map[string]any {
		return map[string]any{"annotations": map[string]any{"cert-manager.io/certificate-name": "hosted-" + project}}
	}
	f := setup(t)
	f.put(path+staying, certificate(staying))
	before, without := f.of(staying), f.code()
	f.put(path+leaving, certificate(leaving))
	if shown := f.must("list", leaving); !strings.Contains(shown, "secrets kube-system/hosted-harbour ") || !strings.Contains(shown, ", the certificate of its domain") {
		t.Fatal(shown)
	}
	f.refused("not the list that was shown", "delete", leaving, without)
	f.refused("not gone from the platform", "check", leaving, "2027-03-31")
	f.must("delete", leaving, f.code())
	if left := f.goes(); len(left) > 0 {
		t.Fatalf("left behind: %v", left)
	}
	if f.of(staying) != before {
		t.Fatal("the other project changed")
	}
	f.must("check", leaving, "2027-03-31")

	for name, metadata := range map[string]map[string]any{"no owner": nil, "another certificate": certificate(staying)} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			code := f.code()
			f.put(path+leaving, metadata)
			f.refused("not the certificate of the project's domain", "delete", leaving, code)
		})
	}
	t.Run("unreadable", func(t *testing.T) {
		f := setup(t)
		f.failRead = "/secrets/hosted-harbour"
		f.refused("check the certificate of the hosted domain", "list", leaving)
	})
}
