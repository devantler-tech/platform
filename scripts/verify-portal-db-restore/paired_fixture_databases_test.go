package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const pairedFixtureTestImage = "ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie"

func TestPairedFixtureDatabasePlan(t *testing.T) {
	k, hold := fixtureDatabaseHold(t, "")
	plan, err := k.planPairedFixtureDatabases("5678", pairedFixtureTestImage, hold)
	if err != nil {
		t.Fatal(err)
	}
	items, ok := plan["items"].([]object)
	if !ok || len(items) != 3 {
		t.Fatal("expected one database policy and two restore destinations")
	}
	const namespace = "portal-recovery-5678"
	network := items[0]
	rules, _ := value(network, "spec", "egress").([]any)
	if str(network, "kind") != "CiliumNetworkPolicy" || str(network, "metadata", "namespace") != namespace ||
		!reflect.DeepEqual(rules, []any{object{"toEntities": []any{"kube-apiserver"}}}) ||
		!reflect.DeepEqual(value(network, "spec", "endpointSelector", "matchLabels"), pairedFixtureDatabaseLabels("5678")) ||
		value(network, "spec", "ingress") != nil {
		t.Fatalf("unexpected database connectivity: %v", network["spec"])
	}
	for i, expected := range []struct{ name, database, owner string }{
		{"portal-restore", "portal", "portal_migrator"},
		{"identity-restore", "zitadel", "zitadel"},
	} {
		db := items[i+1]
		if str(db, "kind") != "Cluster" || str(db, "metadata", "namespace") != namespace ||
			str(db, "metadata", "name") != expected.name || value(db, "spec", "instances") != 1 ||
			str(db, "spec", "imageName") != pairedFixtureTestImage || str(db, "spec", "storage", "storageClass") != "hcloud" ||
			value(db, "spec", "enableSuperuserAccess") != false || str(db, "spec", "affinity", "nodeSelector", baselineLabel) != "true" ||
			str(db, "spec", "bootstrap", "initdb", "database") != expected.database || str(db, "spec", "bootstrap", "initdb", "owner") != expected.owner ||
			!reflect.DeepEqual(value(db, "spec", "inheritedMetadata", "labels"), pairedFixtureDatabaseLabels("5678")) ||
			value(db, "spec", "externalClusters") != nil || value(db, "spec", "plugins") != nil ||
			value(db, "spec", "bootstrap", "recovery") != nil || value(db, "spec", "bootstrap", "initdb", "secret") != nil {
			t.Fatalf("unsafe restore destination %s", expected.name)
		}
	}
	roles, _ := value(items[1], "spec", "managed", "roles").([]any)
	if len(roles) != 1 || !reflect.DeepEqual(roles[0], object{
		"name": "portal_runtime", "ensure": "present", "login": true, "inherit": false,
		"passwordSecret": object{"name": "paired-fixture-portal-runtime"},
	}) || value(items[2], "spec", "managed") != nil {
		t.Fatal("paired destinations do not preserve the scoped portal runtime login")
	}
}

func TestPairedFixtureDatabasePlanRequiresOriginalIsolationAndReclaimedStorage(t *testing.T) {
	for _, fault := range []string{"wrong run", "wrong image", "namespace replaced", "policy changed", "policy revision", "hold changed during planning", "storage retain", "storage changed"} {
		t.Run(fault, func(t *testing.T) {
			k, hold := fixtureDatabaseHold(t, fault)
			run, image := "5678", pairedFixtureTestImage
			switch fault {
			case "wrong run":
				run = "business-site"
			case "wrong image":
				image = "ghcr.io/cloudnative-pg/postgresql:17.11-system-trixie"
			}
			if plan, err := k.planPairedFixtureDatabases(run, image, hold); !errors.Is(err, errRefused) || plan != nil {
				t.Fatal("unverified restore destinations were rendered")
			}
		})
	}
}

func fixtureDatabaseHold(t *testing.T, fault string) (client, pairedFixtureHold) {
	t.Helper()
	hold := pairedFixtureHold{
		NamespaceUID: "10000000-0000-4000-8000-000000000001",
		Policy:       pairedRestoreRevision{UID: "10000000-0000-4000-8000-000000000002", Generation: 1},
	}
	const ns = "portal-recovery-5678"
	plan, err := pairedRestoreHoldPlan("5678")
	if err != nil {
		t.Fatal(err)
	}
	namespace := plan["items"].([]object)[0]
	policy := plan["items"].([]object)[1]
	namespace["metadata"].(object)["uid"] = hold.NamespaceUID
	namespace["status"] = object{"phase": "Active"}
	policy["metadata"].(object)["uid"] = hold.Policy.UID
	policy["metadata"].(object)["generation"] = hold.Policy.Generation
	storage := object{"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass", "metadata": object{"name": "hcloud"},
		"provisioner": "csi.hetzner.cloud", "reclaimPolicy": "Delete", "volumeBindingMode": "WaitForFirstConsumer"}
	switch fault {
	case "namespace replaced":
		namespace["metadata"].(object)["uid"] = "10000000-0000-4000-8000-000000000009"
	case "policy revision":
		policy["metadata"].(object)["generation"] = 2
	case "policy changed":
		policy["spec"].(object)["ingressDeny"] = []any{}
	case "storage retain":
		storage["reclaimPolicy"] = "Retain"
	case "storage changed":
		storage["provisioner"] = "driver.longhorn.io"
	}
	policyReads := 0
	return client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
		if len(input) != 0 {
			t.Fatal("database planning attempted a write")
		}
		switch strings.Join(args[3:], " ") {
		case "get namespaces " + ns + " --ignore-not-found=true -o json":
			return json.Marshal(namespace)
		case "--namespace " + ns + " get ciliumnetworkpolicies.cilium.io restore-isolation --ignore-not-found=true -o json":
			policyReads++
			if fault == "hold changed during planning" && policyReads > 1 {
				policy["metadata"].(object)["generation"] = 2
			}
			return json.Marshal(policy)
		case "get storageclasses.storage.k8s.io hcloud --ignore-not-found=true -o json":
			return json.Marshal(storage)
		default:
			t.Fatalf("unexpected Kubernetes call: %q", args)
			return nil, errRefused
		}
	}}, hold
}
