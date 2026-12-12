package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
)

const (
	fixturePairedRun                = "1234"
	fixturePairedNamespace          = "portal-recovery-1234"
	fixturePairedNamespaceUID       = "10000000-0000-4000-8000-000000000001"
	fixturePairedPortalServiceUID   = "10000000-0000-4000-8000-000000000005"
	fixturePairedIdentityServiceUID = "10000000-0000-4000-8000-000000000006"
	policyKey                       = "ciliumnetworkpolicies.cilium.io/restore-isolation"
	portalKey                       = "clusters.postgresql.cnpg.io/portal-restore"
	identityKey                     = "clusters.postgresql.cnpg.io/identity-restore"
	portalServiceKey                = "services/portal-restore-rw"
	identityServiceKey              = "services/accounts-restore"
)

func TestPairedRestoreBindsTheExactLiveResources(t *testing.T) {
	const run = fixturePairedRun
	const ns = fixturePairedNamespace
	const namespaceUID = fixturePairedNamespaceUID
	const portalServiceUID = fixturePairedPortalServiceUID
	const identityServiceUID = fixturePairedIdentityServiceUID

	for _, trial := range []struct {
		name string
		edit func(map[string]object)
	}{
		{"missing service", func(resources map[string]object) { delete(resources, identityServiceKey) }},
		{"replaced namespace", func(resources map[string]object) {
			resources["namespaces/"+ns]["metadata"].(object)["uid"] = portalServiceUID
		}},
		{"replaced portal database", func(resources map[string]object) {
			resources[portalKey]["metadata"].(object)["uid"] = identityServiceUID
		}},
		{"changed identity generation", func(resources map[string]object) { resources[identityKey]["metadata"].(object)["generation"] = 3 }},
		{"identity database not ready", func(resources map[string]object) { delete(resources[identityKey], "status") }},
		{"changed policy", func(resources map[string]object) { delete(resources[policyKey]["spec"].(object), "egressDeny") }},
		{"policy being deleted", func(resources map[string]object) {
			resources[policyKey]["metadata"].(object)["deletionTimestamp"] = "2026-12-01T10:00:00Z"
		}},
		{"reused service UID", func(resources map[string]object) {
			resources[identityServiceKey]["metadata"].(object)["uid"] = portalServiceUID
		}},
		{"foreign portal service owner", func(resources map[string]object) {
			delete(resources[portalServiceKey]["metadata"].(object), "ownerReferences")
		}},
		{"foreign identity service selector", func(resources map[string]object) {
			resources[identityServiceKey]["spec"].(object)["selector"] = object{ownerKey: "9876"}
		}},
		{"identity service has external IPs", func(resources map[string]object) {
			resources[identityServiceKey]["spec"].(object)["externalIPs"] = []any{"192.0.2.10"}
		}},
		{"identity service has wrong port", func(resources map[string]object) {
			resources[identityServiceKey]["spec"].(object)["ports"] = []any{object{"protocol": "TCP", "port": 80}}
		}},
		{"identity service has wrong target port", func(resources map[string]object) {
			resources[identityServiceKey]["spec"].(object)["ports"] = []any{object{"protocol": "TCP", "port": 443, "targetPort": 8080}}
		}},
		{"exact held pair", nil},
	} {
		t.Run(trial.name, func(t *testing.T) {
			authority, resources := pairedHoldEvidenceFixture(t)
			validPolicy, err := json.Marshal(resources[policyKey]["spec"])
			if err != nil {
				t.Fatal(err)
			}
			if trial.edit != nil {
				trial.edit(resources)
			}
			keys := []string{}
			k := client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
				kind, name := pairedFixtureRead(t, args, input, ns)
				key := kind + "/" + name
				keys = append(keys, key)
				resource, ok := resources[key]
				if !ok {
					return nil, nil
				}
				return json.Marshal(resource)
			}}
			got, err := k.bindPairedRestore(run, authority)
			if trial.edit != nil {
				if err == nil {
					t.Fatal("a foreign or incomplete restore received a binding")
				}
				return
			}
			digest := sha256.Sum256(validPolicy)
			want := pairedRestoreBinding{
				Run: run, NamespaceUID: namespaceUID, PolicySHA256: hex.EncodeToString(digest[:]),
				Policy: authority.Policy, Portal: authority.Portal, Identity: authority.Identity,
				PortalService:   pairedRestoreService{UID: portalServiceUID, ResourceVersion: "15"},
				IdentityService: pairedRestoreService{UID: identityServiceUID, ResourceVersion: "16"},
			}
			if err != nil || got != want {
				t.Fatalf("bound restore does not match the live held pair: %v", err)
			}
			if len(keys) != 6 || keys[len(keys)-1] != policyKey {
				t.Fatalf("expected six reads with the policy checked last, got %v", keys)
			}
		})
	}
}

func pairedHoldEvidenceFixture(t *testing.T) (pairedRestoreAuthority, map[string]object) {
	t.Helper()
	const run = fixturePairedRun
	const ns = fixturePairedNamespace
	authority := pairedRestoreAuthority{
		NamespaceUID: fixturePairedNamespaceUID,
		Policy:       pairedRestoreRevision{UID: "10000000-0000-4000-8000-000000000002", Generation: 1},
		Portal:       pairedRestoreRevision{UID: "10000000-0000-4000-8000-000000000003", Generation: 2},
		Identity:     pairedRestoreRevision{UID: "10000000-0000-4000-8000-000000000004", Generation: 2},
	}
	planned, err := pairedRestoreHoldPlan(run)
	if err != nil {
		t.Fatal(err)
	}
	items := planned["items"].([]object)
	items[0]["metadata"].(object)["uid"] = authority.NamespaceUID
	items[0]["status"] = object{"phase": "Active"}
	items[1]["metadata"].(object)["uid"] = authority.Policy.UID
	items[1]["metadata"].(object)["generation"] = authority.Policy.Generation
	portalService := pairedServiceFixture(ns, "portal-restore-rw", run, fixturePairedPortalServiceUID, "15", 5432, 5432,
		object{"cnpg.io/cluster": "portal-restore", "cnpg.io/instanceRole": "primary"})
	portalService["metadata"].(object)["ownerReferences"] = []any{object{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": "portal-restore", "uid": authority.Portal.UID, "controller": true,
	}}
	return authority, map[string]object{
		"namespaces/" + ns: items[0],
		policyKey:          items[1],
		portalKey:          pairedClusterFixture(ns, "portal-restore", run, authority.Portal),
		identityKey:        pairedClusterFixture(ns, "identity-restore", run, authority.Identity),
		portalServiceKey:   portalService,
		identityServiceKey: pairedServiceFixture(ns, "accounts-restore", run, fixturePairedIdentityServiceUID, "16", 443, 8443,
			object{"app.kubernetes.io/component": "customer-identity", ownerKey: run}),
	}
}

func pairedFixtureRead(t *testing.T, args []string, input []byte, ns string) (string, string) {
	t.Helper()
	prefix := []string{"--context", "admin@prod", "--request-timeout=30s"}
	if len(input) != 0 || len(args) <= len(prefix) || !reflect.DeepEqual(args[:len(prefix)], prefix) {
		t.Fatal("binding must use only protected reads")
	}
	request := args[len(prefix):]
	namespaced := request[0] == "--namespace"
	if namespaced {
		if len(request) < 2 || request[1] != ns {
			t.Fatal("binding read escaped the restore namespace")
		}
		request = request[2:]
	}
	if len(request) != 6 || request[0] != "get" || !reflect.DeepEqual(request[3:], []string{"--ignore-not-found=true", "-o", "json"}) || (request[1] == "namespaces") == namespaced {
		t.Fatal("binding used an unexpected read")
	}
	return request[1], request[2]
}

func pairedClusterFixture(ns, name, run string, ref pairedRestoreRevision) object {
	meta := metadata(name, ns, run)
	meta["uid"], meta["generation"] = ref.UID, ref.Generation
	return object{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": meta,
		"status": object{"conditions": []any{object{"type": "Ready", "status": "True"}}}}
}

func pairedServiceFixture(ns, name, run, uid, version string, port, targetPort int, selector object) object {
	meta := metadata(name, ns, run)
	meta["uid"], meta["resourceVersion"] = uid, version
	return object{"apiVersion": "v1", "kind": "Service", "metadata": meta,
		"spec": object{"type": "ClusterIP", "clusterIP": "10.0.0.10", "selector": selector,
			"ports": []any{object{"port": port, "targetPort": targetPort, "protocol": "TCP"}}}}
}

func TestPairedRestoreAuthorityRefusesUnknownAndIncompleteInput(t *testing.T) {
	for _, input := range []io.Reader{
		strings.NewReader(`{}`),
		strings.NewReader(`{"namespaceUid":"10000000-0000-4000-8000-000000000001","extra":1}`),
		strings.NewReader(strings.Repeat(" ", 17<<10)),
	} {
		if _, err := readPairedRestoreAuthority(input); err == nil {
			t.Fatal("accepted incomplete or unexpected restore authorization")
		}
	}
}
