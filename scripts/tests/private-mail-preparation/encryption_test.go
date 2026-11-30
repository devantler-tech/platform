package preparation_test

import (
	"reflect"
	"testing"
)

// TestEncryptedReplacementKeepsKeysOutsideTheWorkload checks the rendered CSI
// boundary rather than inferring encryption from a claim or class name.
func TestEncryptedReplacementKeepsKeysOutsideTheWorkload(t *testing.T) {
	objects := render(t, "k8s/bases/apps/email-encrypted-storage")
	if len(objects) != 7 {
		t.Fatal("storage preparation must contain its scoped store, key binding, two classes and their three claims")
	}
	for name, engine := range map[string]string{"email-encrypted": "v1", "email-encrypted-v2": "v2"} {
		class := object(t, objects, "StorageClass", name)
		if class["provisioner"] != "driver.longhorn.io" || class["reclaimPolicy"] != "Retain" || class["volumeBindingMode"] != "WaitForFirstConsumer" || class["allowVolumeExpansion"] != true {
			t.Fatalf("%s must retain data and keep the CSI scheduling and expansion model", name)
		}
		annotations, _ := mapping(t, class["metadata"])["annotations"].(map[string]any)
		if annotations["storageclass.kubernetes.io/is-default-class"] == "true" {
			t.Fatalf("%s must remain opt-in", name)
		}
		parameters := mapping(t, class["parameters"])
		for key, want := range map[string]any{"encrypted": "true", "dataEngine": engine, "fsType": "ext4", "numberOfReplicas": "3"} {
			if parameters[key] != want {
				t.Fatalf("%s CSI parameter %s = %v, want %v", name, key, parameters[key], want)
			}
		}
		for _, phase := range []string{"node-stage", "node-publish", "node-expand"} {
			if parameters["csi.storage.k8s.io/"+phase+"-secret-name"] != "email-storage-key" || parameters["csi.storage.k8s.io/"+phase+"-secret-namespace"] != "private-mail" {
				t.Fatalf("%s %s must retain the exact operational key reference", name, phase)
			}
		}
		for _, phase := range []string{"provisioner", "controller-publish", "controller-expand"} {
			if parameters["csi.storage.k8s.io/"+phase+"-secret-name"] != nil || parameters["csi.storage.k8s.io/"+phase+"-secret-namespace"] != nil {
				t.Fatalf("%s must keep secret references on the node path", name)
			}
		}
	}

	key := mapping(t, object(t, objects, "ExternalSecret", "email-storage-key")["spec"])
	if !reflect.DeepEqual(key["secretStoreRef"], map[string]any{"kind": "SecretStore", "name": "email-storage"}) {
		t.Fatal("operational key must resolve through its dedicated namespaced store")
	}
	store := mapping(t, object(t, objects, "SecretStore", "email-storage")["spec"])
	vault := mapping(t, mapping(t, store["provider"])["vault"])
	auth := mapping(t, mapping(t, vault["auth"])["kubernetes"])
	if auth["role"] != "email-storage" || !reflect.DeepEqual(auth["serviceAccountRef"], map[string]any{"name": "private-mail"}) {
		t.Fatal("key store must authenticate using only the existing namespaced Email identity")
	}
	target := mapping(t, key["target"])
	if target["name"] != "email-storage-key" || target["creationPolicy"] != "Orphan" || target["deletionPolicy"] != "Retain" || target["immutable"] != true {
		t.Fatal("key must survive controller/source loss and refuse replacement by a changed source value")
	}
	data := sequence(t, key["data"])
	if len(data) != 1 || !reflect.DeepEqual(data[0], map[string]any{"secretKey": "CRYPTO_KEY_VALUE", "remoteRef": map[string]any{"key": "infrastructure/email/storage", "property": "passphrase"}}) {
		t.Fatal("key binding must read only the declared existing Email service key")
	}
	template := mapping(t, target["template"])
	values := mapping(t, template["data"])
	if values["CRYPTO_KEY_VALUE"] != "{{ .CRYPTO_KEY_VALUE }}" || values["CRYPTO_KEY_PROVIDER"] != "secret" {
		t.Fatal("CSI secret must receive the external key, never a committed value")
	}
	if key["dataFrom"] != nil {
		t.Fatal("storage preparation must never generate or silently rotate an encryption key")
	}

	pvc := object(t, objects, "PersistentVolumeClaim", "email-data-encrypted")
	metadata := mapping(t, pvc["metadata"])
	if metadata["namespace"] != "private-mail" || mapping(t, metadata["annotations"])["kustomize.toolkit.fluxcd.io/prune"] != "disabled" {
		t.Fatal("replacement data must stay in the retained Email namespace")
	}
	if labels, _ := metadata["labels"].(map[string]any); labels["platform.devantler.tech/storage-stage"] != "prepared" {
		t.Fatal("an unconsumed replacement claim must carry the prepared-storage health marker")
	}
	spec := mapping(t, pvc["spec"])
	if spec["storageClassName"] != "email-encrypted" || !reflect.DeepEqual(spec["accessModes"], []any{"ReadWriteOnce"}) || mapping(t, mapping(t, spec["resources"])["requests"])["storage"] != "2Gi" {
		t.Fatal("replacement must explicitly request the encrypted class with existing capacity and access mode")
	}
}

// TestProductionServesTheMailStoreFromEncryptedStorage pins the maintainer's
// copy-based cutover (#5387): production serves from the encrypted claim after
// a verified one-time copy, and the original claim stays unchanged, declared
// and mounted read-only only by that copy step, as the rollback.
func TestProductionServesTheMailStoreFromEncryptedStorage(t *testing.T) {
	for _, path := range []string{"k8s/bases/apps", "k8s/providers/docker/apps"} {
		for _, o := range render(t, path) {
			metadata := mapping(t, o["metadata"])
			for _, name := range []string{"email-storage", "email-storage-key", "email-encrypted", "email-encrypted-v2", "email-data-encrypted", "email-data-encrypted-v2", "email-data-encrypted-1x"} {
				if metadata["name"] == name {
					t.Fatalf("only production holds the storage key, so only production selects encrypted storage: %s", path)
				}
			}
		}
	}
	production := render(t, "k8s/providers/hetzner/apps")
	assertRetainedMailStorage(t, production)
	original := object(t, production, "PersistentVolumeClaim", "private-mail-data")
	if mapping(t, original["spec"])["storageClassName"] == "email-encrypted" {
		t.Fatal("the original claim cannot be encrypted by changing its class; it stays the rollback")
	}
	encrypted := object(t, production, "PersistentVolumeClaim", "email-data-encrypted")
	if mapping(t, encrypted["spec"])["storageClassName"] != "email-encrypted" || mapping(t, mapping(t, encrypted["metadata"])["annotations"])["kustomize.toolkit.fluxcd.io/prune"] != "disabled" {
		t.Fatal("the serving claim must use the encrypted class and survive a failed deployment")
	}
	if labels, _ := mapping(t, encrypted["metadata"])["labels"].(map[string]any); labels["platform.devantler.tech/storage-stage"] != nil {
		t.Fatal("the serving claim must leave the prepared-storage health exception and wait for binding")
	}
	if mapping(t, object(t, production, "StorageClass", "email-encrypted")["parameters"])["encrypted"] != "true" {
		t.Fatal("the serving class must encrypt at rest")
	}
	if mapping(t, object(t, production, "StorageClass", "email-encrypted-v2")["parameters"])["encrypted"] != "true" {
		t.Fatal("the V2 migration destination must encrypt at rest")
	}
	destination := object(t, production, "PersistentVolumeClaim", "email-data-encrypted-v2")
	metadata := mapping(t, destination["metadata"])
	spec := mapping(t, destination["spec"])
	labels, _ := metadata["labels"].(map[string]any)
	if metadata["namespace"] != "private-mail" ||
		mapping(t, metadata["annotations"])["kustomize.toolkit.fluxcd.io/prune"] != "disabled" ||
		labels["platform.devantler.tech/storage-stage"] != nil ||
		spec["storageClassName"] != "email-encrypted-v2" || spec["volumeMode"] != "Filesystem" ||
		!reflect.DeepEqual(spec["accessModes"], []any{"ReadWriteOnce"}) ||
		mapping(t, mapping(t, spec["resources"])["requests"])["storage"] != "2Gi" ||
		spec["volumeName"] != nil || spec["dataSource"] != nil || spec["dataSourceRef"] != nil {
		t.Fatal("the V2 destination must be a distinct, retained 2 GiB filesystem claim that waits for binding")
	}
	pod := mapping(t, mapping(t, mapping(t, object(t, production, "StatefulSet", "private-mail")["spec"])["template"])["spec"])
	volumes := map[string]map[string]any{}
	for _, item := range sequence(t, pod["volumes"]) {
		volume := mapping(t, item)
		if claim, ok := volume["persistentVolumeClaim"].(map[string]any); ok {
			volumes[stringField(t, volume, "name")] = claim
		}
	}
	if len(volumes) != 1 || volumes["v2-data"]["claimName"] != "email-data-encrypted-v2" || volumes["v2-data"]["readOnly"] == true {
		t.Fatal("the server must mount only the verified V2 claim")
	}
	server := ""
	for _, item := range sequence(t, pod["containers"]) {
		container := mapping(t, item)
		if container["name"] == "private-mail" {
			server = stringField(t, container, "image")
		}
	}
	expected := map[string]bool{"select-mail-store": true, "configure": true, "private-mail": true}
	for index, group := range []string{"initContainers", "containers"} {
		for position, item := range sequence(t, pod[group]) {
			container := mapping(t, item)
			name := stringField(t, container, "name")
			if !expected[name] {
				continue
			}
			delete(expected, name)
			mounts := map[string]map[string]any{}
			for _, mountItem := range sequence(t, container["volumeMounts"]) {
				mount := mapping(t, mountItem)
				mounts[stringField(t, mount, "mountPath")] = mount
				if mount["name"] == "legacy-data" || mount["name"] == "data" {
					t.Fatal("the retained original claims must not mount")
				}
			}
			lockMount, hasLockMount := mounts["/var/lib/stalwart"]
			if name == "configure" {
				if lockMount["name"] != "v2-data" || lockMount["readOnly"] == true ||
					lockMount["subPath"] != nil || lockMount["subPathExpr"] != nil {
					t.Fatal("the signed bootstrap image must lock the same V2 filesystem it configures")
				}
			} else if hasLockMount {
				t.Fatalf("%s unexpectedly mounts the bootstrap lock path", name)
			}
			selecting := name == "select-mail-store"
			routeMount := "/etc/stalwart/config.json"
			if selecting {
				routeMount = "/store-selection"
			}
			route, data := mounts[routeMount], mounts["/var/lib/stalwart-v2"]
			if route["name"] != "serving-storage" || (route["readOnly"] == true) == selecting ||
				!selecting && route["subPath"] != "config.json" ||
				data["name"] != "v2-data" || (data["readOnly"] == true) != selecting {
				t.Fatalf("%s does not use the shared fenced storage route", name)
			}
			if selecting && (index != 0 || position != 0 || container["image"] != server) {
				t.Fatal("the selector must run before setup with the server's signed image")
			}
		}
	}
	if len(expected) != 0 {
		t.Fatalf("missing storage consumers: %v", expected)
	}
}

// The 1.x store gets its own retained claim, with the serving claim's class and room
// for the migration.
func TestThe1xStoreHasItsOwnEncryptedClaim(t *testing.T) {
	if object(t, render(t, "k8s/bases/apps/email-encrypted-storage"), "PersistentVolumeClaim", "email-data-encrypted-1x")["metadata"].(map[string]any)["annotations"].(map[string]any)["kustomize.toolkit.fluxcd.io/prune"] != "disabled" {
		t.Fatal("the claim itself must be retained")
	}
	claim := object(t, render(t, "k8s/providers/hetzner/apps"), "PersistentVolumeClaim", "email-data-encrypted-1x")
	metadata := mapping(t, claim["metadata"])
	if metadata["namespace"] != "private-mail" || mapping(t, metadata["annotations"])["kustomize.toolkit.fluxcd.io/prune"] != "disabled" {
		t.Fatal("the claim must survive a failed deployment")
	}
	want := map[string]any{"storageClassName": "email-encrypted-v2", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
		"resources": map[string]any{"requests": map[string]any{"storage": "4Gi"}}}
	if !reflect.DeepEqual(mapping(t, claim["spec"]), want) {
		t.Fatalf("the claim is %v, want %v", claim["spec"], want)
	}
}
