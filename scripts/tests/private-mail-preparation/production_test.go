package preparation_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/devantler-tech/platform/internal/recipient"
)

const productionInfrastructure = "k8s/providers/hetzner/infrastructure/services"

func TestProductionInfrastructureOwnsStalwart(t *testing.T) {
	object(t, render(t, productionInfrastructure), "StatefulSet", "private-mail")
	for _, path := range []string{"k8s/providers/hetzner/infrastructure", "k8s/providers/hetzner/apps"} {
		for _, item := range render(t, path) {
			if item["kind"] == "StatefulSet" && mapping(t, item["metadata"])["name"] == "private-mail" {
				t.Fatalf("%s would compete with the Stalwart Flux Kustomization", path)
			}
		}
	}
}

func TestProductionStalwartFollowsInfrastructureTenants(t *testing.T) {
	stages := render(t, "k8s/clusters/prod")
	stalwart := object(t, stages, "Kustomization", "infrastructure-services")
	spec := mapping(t, stalwart["spec"])
	dependencies := sequence(t, spec["dependsOn"])
	if len(dependencies) != 1 || mapping(t, dependencies[0])["name"] != "infrastructure-tenants" {
		t.Fatal("Stalwart must reconcile after the AWS infrastructure tenant can publish its SMTP credential")
	}
	if spec["path"] != strings.TrimPrefix(productionInfrastructure, "k8s/") || spec["wait"] != true {
		t.Fatal("production must wait for Stalwart from its own infrastructure path")
	}
	apps := object(t, stages, "Kustomization", "apps")
	appsDependencies := sequence(t, mapping(t, apps["spec"])["dependsOn"])
	if len(appsDependencies) != 1 || mapping(t, appsDependencies[0])["name"] != "infrastructure-services" {
		t.Fatal("production apps must wait for Stalwart before reconciling")
	}

	tenants := object(t, stages, "Kustomization", "infrastructure-tenants")
	tenantPath, ok := mapping(t, tenants["spec"])["path"].(string)
	if !ok || tenantPath == "" {
		t.Fatal("production must configure an infrastructure tenant path")
	}
	mailObjects := render(t, productionInfrastructure)
	tenantObjects := render(t, "k8s/"+tenantPath)
	for _, grant := range []struct{ kind, name, externalName string }{
		{"Policy", "infra-email-aliases-readonly", "infra-email-aliases-readonly"},
		{"Policy", "infra-email-drift-readonly", "infra-email-drift-readonly"},
		{"Policy", "infra-email-storage-readonly", "infra-email-storage-readonly"},
		{"AuthBackendRole", "email-drift-check", "auth/kubernetes/role/email-drift-check"},
		{"AuthBackendRole", "email-storage", "auth/kubernetes/role/email-storage"},
	} {
		resource := object(t, mailObjects, grant.kind, grant.name)
		metadata := mapping(t, resource["metadata"])
		annotations := mapping(t, metadata["annotations"])
		if metadata["namespace"] != "openbao" || annotations["crossplane.io/external-name"] != grant.externalName {
			t.Errorf("%s must keep its OpenBao identity", grant.name)
		}
		if _, exists := annotations["kustomize.toolkit.fluxcd.io/prune"]; exists {
			t.Errorf("%s still has a temporary Flux handoff annotation", grant.name)
		}
		policies := sequence(t, mapping(t, resource["spec"])["managementPolicies"])
		if !reflect.DeepEqual(policies, []any{"Observe", "Create", "Update", "LateInitialize"}) {
			t.Errorf("%s must keep its existing Crossplane management policies", grant.name)
		}
		for _, tenantObject := range tenantObjects {
			if tenantObject["kind"] == grant.kind && mapping(t, tenantObject["metadata"])["name"] == grant.name {
				t.Errorf("the tenant stage still owns mail grant %s", grant.name)
			}
		}
	}
}

// TestProductionAdministrationUsesEncryptedSettings checks the production configuration boundary.
func TestProductionAdministrationUsesEncryptedSettings(t *testing.T) {
	objects := render(t, productionInfrastructure)
	sts := object(t, objects, "StatefulSet", "private-mail")
	pod := mapping(t, mapping(t, mapping(t, sts["spec"])["template"])["spec"])
	initializers := sequence(t, pod["initContainers"])
	// 1.x has one claim, and its setup refuses any other store. 0.16 first selects its store.
	selects := len(initializers) == 2 && mapping(t, initializers[0])["name"] == "select-mail-store"
	if !selects && len(initializers) != 1 || mapping(t, initializers[len(initializers)-1])["name"] != "configure" || len(sequence(t, pod["containers"])) != 2 {
		t.Fatal("production must initialize its own store before serving administration through the client proxy")
	}
	secret := object(t, objects, "Secret", "private-mail-settings")
	if mapping(t, secret["metadata"])["namespace"] != "private-mail" || secret["data"] != nil {
		t.Fatal("production settings must bind only to the mail workload")
	}
	values := mapping(t, secret["stringData"])
	value, ok := values["settings.json"].(string)
	if len(values) != 1 || !ok || !strings.HasPrefix(value, "ENC[AES256_GCM,") {
		t.Fatal("private production settings must remain encrypted in rendered source")
	}
	age := sequence(t, mapping(t, secret["sops"])["age"])
	if len(age) != 1 {
		t.Fatal("production settings must use the existing production recovery recipient")
	}
	key, ok := mapping(t, age[0])["recipient"].(string)
	if !ok || !recipient.MatchesProduction(key) {
		t.Fatal("production settings recipient does not match the approved production recipient")
	}
	ports := sequence(t, mapping(t, object(t, objects, "Service", "private-mail")["spec"])["ports"])
	if len(ports) != 1 || mapping(t, ports[0])["port"] != 8080 {
		t.Fatal("administration activation must expose only normal management")
	}
	route := object(t, objects, "HTTPRoute", "private-mail")
	annotations := mapping(t, mapping(t, route["metadata"])["annotations"])
	if annotations["gethomepage.dev/name"] != "Stalwart" || annotations["gethomepage.dev/group"] != "Email" || annotations["gethomepage.dev/icon"] != "stalwart.svg" {
		t.Fatal("production must register Stalwart with its logo in the Email section")
	}
	for _, o := range objects {
		m, _ := o["metadata"].(map[string]any)
		if m["namespace"] == "private-mail" && (o["kind"] == "TCPRoute" || o["kind"] == "TLSRoute" || o["kind"] == "UDPRoute") {
			t.Fatal("administration must not activate public mail transport")
		}
	}
}
