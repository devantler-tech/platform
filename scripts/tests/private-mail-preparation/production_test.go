package preparation_test

import (
	"reflect"
	"strings"
	"testing"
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
	if len(age) != 1 || mapping(t, age[0])["recipient"] != "age1pq10k6q3qkp3uz83wny93ymgf4l6pme2pq4fxt2z3z6xgyek5z2ve9m98y30ev8w5vp327zk9kvwzjj8rtpz94vsqc7wauksyawvvy9sa8e8yxpq5jhnsvcjk7gjd93gpnjxftz24hd437y9a5c8tttfstyxr200f6vksgwn5c3pnx8fxgz8qvew0c0ugpegxp4dlqqvepsht5pppu0utqmkc5zfeck6gq5h7en3rkj6z5903ktcwncrwufq2whh249qenz2w9clggpajjhjyjz5zech96zvuxqe23mdwlkrzjf3jt76azqef59gyr4ya7m9xh9xuj9p0qgy6vh039u3fh3098vdspgs5pszwnj9xqq862tg9nlk2x626tuewjscjt8k5hxkelafq3uz5zt3u5cdngfg59yqsp6dgwhxeuqpv705v6ez2u896ddzjca50qye59g64vr75lc93vrqf4js5f4agxy9gz3cqauw3sj8fclvfaml4n072gnutkktnmyespz60px3ayj0tkqds8h4cakj5hfcr95dzxglrpfpppsnfe5jxe9fz7f6gcxwxmxl4t3hmcy5ef03pw36yezalwy05jppz7t4snprgvrusf8lx9jq3jvtqy2jeeg7ksy2pjcz7fnyc0g9aufp0sp7dj9auq0twfuxzh9nd60jsy3lfx8d4pkkwqzpcqhzawsvct9ks2vujjtw9cuhqlvfx3gq500p39yqhyuj0cp7eax8qnqpjtzygzd8du3g6cj2evv5k5ejs53yjaykypxxxzma8lykgcw999528pttceq9aqxd9f5wl52kkpmhqntquxqrujrqp4gzewpvzc042kj8564fly4tf8k5dsjky3y6w0zrcu2qvss8a5zjxn7w935q24gpszqw6sty3r58a29yuepu4ek99r5ep9zzjzzkx2qq6l752u7q9fhw7ugm8ajkn8ukv4xhyhuvuaawrgxxyvqshvzjtg079vgffnk8wqnj0f8xeguwl40ydfvz4tcst5m8vgpjc88eztxwa3cgpkp95jvqrttgtd0gxy66d34gcvzku5eyx2gcrpdxr3xwv7ewhqs8ddu296v56wzjkqtc7uvwe9hh0rezefuy34gvrlwrnyqy4ffezpkzwl9zffa39g76p58wusspgtrcjdg3tecz5rggwjg4snjru6rwpjevzc20fmljuf426gfvq26ua2mgpcat3q85cszh627eun9jt6epmzvdyv49f4e8y2ssw5yz58yy9qy2pjvyfk4fztjwda3azlyw3dwppdgtsp523gtfzfug0yjjwdx30acdvn06hrdngng4y89swudwzxqk5cp2cqe8g6k2scm8jhvwdcel992tdzzavgk7xnkjc6vghdg7tyw8cau7zdk4svp2t0whd7l7d92mdg9vwqh6uwhxhly28fhhdrkvfdx9ndhdq28hs5mgcjk6kk8fpsy6hgr2q7k8m3398ydx46uzz6khautuegewhmhj0cvz9z8jptw4vs98kwkd5qgy704w3h7t55zh0vrkzusngzvvqyyshykfstyp0dv0sse8lcw30j3xa7n9uxgz0yx7k49pxdr0jxmjkrssuxf4sxv3s2gvg2hq6rxzd8ef76mnkg3xv0mc7t7v2z9ken9ucxrn9zvmm8crghj0w5n7aksnpmzn8v5j7wkt96scpt08vs5mqtk20j9tw5rfyd6hpd5fd0hz5g02fekcayt3azwjfmtwzj5ngvvp5kp783r9vzan2ryrwukljyndtjyugw4qz0r436a725rcdp5ap7g8kys0dmd20sp3zn7jhhu0qxum4ktfcm4wmgpd302e8nx0sad0qkswpp53vfa5dn8802kh8e972sx32h5xa70grr7wfu89uw7rnu97439f6c5t4k0v6e6xvkczc5p" {
		t.Fatal("production settings must use the existing production recovery recipient")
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
