package preparation_test

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	servingOverlay = "k8s/providers/hetzner/apps/private-mail"
	overlay1x      = "k8s/providers/hetzner/apps/private-mail-1x"
	image1x        = "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@sha256:"
)

func mailPod(t *testing.T, objects []map[string]any) map[string]any {
	t.Helper()
	return mapping(t, mapping(t, mapping(t, object(t, objects, "StatefulSet", "private-mail")["spec"])["template"])["spec"])
}

// mounts are the paths of a container's volumes, with the claims seen whole.
func mounts(t *testing.T, container map[string]any) map[string]string {
	t.Helper()
	found := map[string]string{}
	for _, item := range sequence(t, container["volumeMounts"]) {
		mount := mapping(t, item)
		value := stringField(t, mount, "name")
		if mount["readOnly"] == true {
			value += " ro"
		}
		if mount["subPath"] != nil || mount["subPathExpr"] != nil {
			value += fmt.Sprintf(" %v%v", mount["subPath"], mount["subPathExpr"])
		}
		found[stringField(t, mount, "mountPath")] = value
	}
	return found
}

// The overlay runs, in this order: the copy, which only reads the old claim; the setup
// and the server, which see the new claim alone; and between them the retirement.
func TestThe1xOverlayAdoptsTheStoreInOneStart(t *testing.T) {
	pod := mailPod(t, render(t, overlay1x))
	claims := map[string]string{}
	for _, item := range sequence(t, pod["volumes"]) {
		volume := mapping(t, item)
		if claim, ok := volume["persistentVolumeClaim"].(map[string]any); ok {
			claims[stringField(t, volume, "name")] = stringField(t, claim, "claimName")
			if claim["readOnly"] == true {
				t.Error("the claim's volume must be writable for the retirement")
			}
		}
		if volume["name"] == "migration-temporary" && !reflect.DeepEqual(volume["emptyDir"], map[string]any{"medium": "Memory", "sizeLimit": "256Mi"}) {
			t.Error("the scratch copy must be in memory that ends with the Pod")
		}
	}
	if !maps.Equal(claims, map[string]string{"data-1x": "email-data-encrypted-1x", "v2-data": "email-data-encrypted-v2"}) {
		t.Errorf("the Pod mounts %v", claims)
	}
	wantMounts := map[string]map[string]string{
		"migrate": {"/var/lib/stalwart-v2": "v2-data ro", "/var/lib/stalwart": "data-1x", "/tmp": "migration-temporary"},
		"configure": {"/etc/stalwart/config.json": "datastore ro config.json<nil>", "/var/lib/stalwart": "data-1x", "/etc/private-mail": "private-inputs ro",
			"/etc/stalwart/tls": "tls ro", "/tmp": "initialization-temporary"},
		"retire":       {"/var/lib/stalwart-v2": "v2-data", "/var/lib/stalwart": "data-1x"},
		"private-mail": {"/etc/stalwart/config.json": "datastore ro config.json<nil>", "/var/lib/stalwart": "data-1x", "/etc/stalwart/tls": "tls ro", "/tmp": "temporary"},
	}
	wantArgs := map[string][]any{
		"migrate": {"--source=/var/lib/stalwart-v2", "--target=/var/lib/stalwart", "--rerun"},
		"configure": {"--proxy-client-ip=true", "--mail-proxy-source=10.0.1.250", "--hostname=mail.devantler.tech", "--web-hostname=stalwart.${domain}",
			"--runtime-version=1.2.1", "--migrated-store", "--webmail-hostname=mail.${domain}"},
		"retire": {"--source=/var/lib/stalwart-v2", "--target=/var/lib/stalwart"},
	}
	wantCommand := map[string][]any{
		"migrate": {"/usr/local/bin/private-mail-bootstrap", "migrate"},
		"retire":  {"/usr/local/bin/private-mail-bootstrap", "retire"},
	}
	var order []string
	for _, item := range sequence(t, pod["initContainers"]) {
		container := mapping(t, item)
		name := stringField(t, container, "name")
		order = append(order, name)
		if container["restartPolicy"] != "Never" {
			t.Errorf("%s restarts in place", name)
		}
		if command, _ := container["command"].([]any); !reflect.DeepEqual(command, wantCommand[name]) || !reflect.DeepEqual(container["args"], wantArgs[name]) {
			t.Errorf("%s runs %v %v", name, container["command"], container["args"])
		}
		if name != "configure" {
			security := mapping(t, container["securityContext"])
			if !reflect.DeepEqual(security["capabilities"], map[string]any{"drop": []any{"ALL"}}) || security["readOnlyRootFilesystem"] != true || security["allowPrivilegeEscalation"] != false || container["env"] != nil {
				t.Errorf("%s is not restricted", name)
			}
		}
	}
	if !slices.Equal(order, []string{"migrate", "configure", "retire"}) {
		t.Errorf("the containers before the server are %v", order)
	}
	objects := render(t, overlay1x)
	for name, want := range wantMounts {
		group := "initContainers"
		if name == "private-mail" {
			group = "containers"
		}
		if found := mounts(t, mailContainer(t, objects, group, name)); !maps.Equal(found, want) {
			t.Errorf("%s mounts %v, want %v", name, found, want)
		}
	}
	if limits := mapping(t, mapping(t, mailContainer(t, objects, "initContainers", "migrate")["resources"])["limits"]); limits["memory"] != "2Gi" {
		t.Errorf("the migration's limit is %v", limits["memory"])
	}
	server := mailContainer(t, objects, "containers", "private-mail")["image"]
	for _, name := range order {
		if image := mailContainer(t, objects, "initContainers", name)["image"]; image != server {
			t.Errorf("%s runs %v, and the server %v", name, image, server)
		}
	}
	_, check := driftCheckPod(t, objects)
	if !reflect.DeepEqual(check["args"], wantArgs["configure"]) || check["image"] != server {
		t.Error("the drift check declares something else than the setup")
	}
	labels, _ := mapping(t, object(t, objects, "PersistentVolumeClaim", "email-data-encrypted-1x")["metadata"])["labels"].(map[string]any)
	if labels["platform.devantler.tech/storage-stage"] != nil {
		t.Error("the deployment must wait for the claim that the server uses")
	}
}

// The overlay changes the server's Pod, its claim's health marker and the check's
// arguments. Everything else, the claims included, stays what it is today.
func TestThe1xOverlayChangesNothingElse(t *testing.T) {
	today, overlay := render(t, servingOverlay), render(t, overlay1x)
	if len(today) != len(overlay) {
		t.Fatalf("the overlay has %d objects, want %d", len(overlay), len(today))
	}
	for i, want := range today {
		got := overlay[i]
		name := fmt.Sprint(want["kind"], "/", mapping(t, want["metadata"])["name"])
		switch name {
		case "StatefulSet/private-mail":
			mailPod(t, today)["initContainers"], mailPod(t, overlay)["initContainers"] = nil, nil
			mailPod(t, today)["volumes"], mailPod(t, overlay)["volumes"] = nil, nil
			for _, objects := range [][]map[string]any{today, overlay} {
				delete(mailContainer(t, objects, "containers", "private-mail"), "volumeMounts")
			}
		case "CronJob/private-mail-drift-check":
			for _, objects := range [][]map[string]any{today, overlay} {
				_, check := driftCheckPod(t, objects)
				delete(check, "args")
			}
		case "PersistentVolumeClaim/email-data-encrypted-1x":
			delete(mapping(t, want["metadata"]), "labels")
			delete(mapping(t, got["metadata"]), "labels")
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the overlay changes %s", name)
		}
	}
}

// The server's version, its Pod and its image change together, in one revision.
func TestProductionSelectsOneServerGeneration(t *testing.T) {
	objects := render(t, "k8s/providers/hetzner/apps")
	adopts := false
	for _, item := range sequence(t, mailPod(t, objects)["initContainers"]) {
		adopts = adopts || mapping(t, item)["name"] == "migrate"
	}
	image := stringField(t, mailContainer(t, objects, "containers", "private-mail"), "image")
	if adopts != strings.HasPrefix(image, image1x) {
		t.Fatalf("the Pod is of 1.x: %v, and its image is %s", adopts, image)
	}
	overlay := servingOverlay
	if adopts {
		// Only the image that the rehearsal ran on a restored backup may take over.
		rehearsed, err := os.ReadFile(filepath.Join(root(), "scripts/verify-email-data-recovery/candidate-image.txt"))
		if err != nil || strings.TrimSuffix(string(rehearsed), "\n") != image {
			t.Fatalf("production selects %s, which was not rehearsed", image)
		}
		overlay = overlay1x
	}
	if !reflect.DeepEqual(mailPod(t, objects)["initContainers"], mailPod(t, render(t, overlay))["initContainers"]) {
		t.Fatal("production changes the overlay's Pod")
	}
}

// The registered webmail is the one that people reach.
func TestThe1xOverlayRegistersTheWebmailsHost(t *testing.T) {
	route := object(t, render(t, "k8s/providers/hetzner/apps/bulwark"), "HTTPRoute", "bulwark")
	hosts := sequence(t, mapping(t, route["spec"])["hostnames"])
	arguments := sequence(t, mailContainer(t, render(t, overlay1x), "initContainers", "configure")["args"])
	if len(hosts) != 1 || !slices.Contains(arguments, any("--webmail-hostname="+hosts[0].(string))) {
		t.Fatalf("the webmail's host is %v, and the setup has %v", hosts, arguments)
	}
}
