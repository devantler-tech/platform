package preparation_test

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/platform/internal/maildrift"
)

const (
	servingOverlay        = "k8s/providers/hetzner/infrastructure/stalwart/server"
	overlay1x             = "k8s/providers/hetzner/infrastructure/stalwart"
	image1x               = "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@sha256:"
	excludedBackupVolumes = "backup.velero.io/backup-volumes-excludes"
)

func mailPodTemplate(t *testing.T, objects []map[string]any) map[string]any {
	t.Helper()
	return mapping(t, mapping(t, object(t, objects, "StatefulSet", "private-mail")["spec"])["template"])
}

func mailPod(t *testing.T, objects []map[string]any) map[string]any {
	t.Helper()
	return mapping(t, mailPodTemplate(t, objects)["spec"])
}

func temporaryDriftWriter(t *testing.T, objects []map[string]any) bool {
	t.Helper()
	template := mailPodTemplate(t, objects)
	annotations, _ := mapping(t, template["metadata"])["annotations"].(map[string]any)
	setup := mailContainer(t, objects, "initContainers", "configure")
	var volume map[string]any
	for _, item := range sequence(t, mailPod(t, objects)["volumes"]) {
		candidate := mapping(t, item)
		if candidate["name"] == maildrift.WriterVolume {
			if volume != nil {
				t.Fatal("the drift exercise must use exactly one writer volume")
			}
			volume = candidate
		}
	}
	if volume == nil && setup["env"] == nil && annotations[excludedBackupVolumes] != maildrift.WriterVolume {
		return false
	}
	want := map[string]any{"name": maildrift.WriterVolume, "emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "1Mi"}}
	if annotations[excludedBackupVolumes] != maildrift.WriterVolume || !reflect.DeepEqual(volume, want) {
		t.Fatal("the drift exercise must exclude only its memory-backed writer volume from backups")
	}
	env := sequence(t, setup["env"])
	if len(env) != 1 {
		t.Fatal("the drift exercise must add exactly one setup environment entry")
	}
	expiry := mapping(t, env[0])
	value := stringField(t, expiry, "value")
	until, err := time.Parse(time.RFC3339, value)
	if len(expiry) != 2 || expiry["name"] != maildrift.WriterUntilEnv || err != nil || until.UTC().Format(time.RFC3339) != value {
		t.Fatal("the drift exercise must declare its writer expiry as an absolute UTC timestamp")
	}
	return true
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

// The Pod runs the setup and the server, and both see the new claim alone. Nothing copies,
// retires or mounts the old store any more.
func TestThe1xOverlayServesTheMigratedStoreAlone(t *testing.T) {
	objects := render(t, overlay1x)
	pod := mailPod(t, objects)
	armed := temporaryDriftWriter(t, objects)
	claims := map[string]string{}
	for _, item := range sequence(t, pod["volumes"]) {
		volume := mapping(t, item)
		if claim, ok := volume["persistentVolumeClaim"].(map[string]any); ok {
			claims[stringField(t, volume, "name")] = stringField(t, claim, "claimName")
			if claim["readOnly"] == true {
				t.Error("the server must write to its claim")
			}
		}
	}
	if !maps.Equal(claims, map[string]string{"data-1x": "email-data-encrypted-1x"}) {
		t.Errorf("the Pod mounts %v", claims)
	}
	arguments := []any{"--proxy-client-ip=true", "--mail-proxy-source=10.0.1.250", "--hostname=mail.devantler.tech", "--web-hostname=stalwart.${domain}",
		"--mta-sts-enforce", "--oidc-issuer=https://dex.${domain}", "--runtime-version=1.3.2", "--migrated-store", "--webmail-hostname=mail.${domain}",
		"--portal-booking-account", "--bookkeeper-sandbox-mailbox"}
	initializers := sequence(t, pod["initContainers"])
	if len(initializers) != 1 {
		t.Fatalf("%d containers run before the server", len(initializers))
	}
	setup := mapping(t, initializers[0])
	if setup["name"] != "configure" || setup["restartPolicy"] != "Never" || setup["terminationMessagePolicy"] != "FallbackToLogsOnError" ||
		!reflect.DeepEqual(setup["args"], arguments) {
		t.Errorf("the setup runs %v %v", setup["command"], setup["args"])
	}
	command := sequence(t, setup["command"])
	if len(command) != 5 || !slices.Equal(command[:3], []any{"/usr/bin/sh", "-eu", "-c"}) ||
		command[4] != "configure-private-mail" {
		t.Fatalf("the setup uses an unexpected command: %v", command)
	}
	for name, want := range map[string]map[string]string{
		"configure": {"/etc/stalwart/config.json": "datastore ro config.json<nil>", "/var/lib/stalwart": "data-1x", "/etc/private-mail": "private-inputs ro",
			"/etc/stalwart/tls": "tls ro", "/tmp": "initialization-temporary"},
		"private-mail": {"/etc/stalwart/config.json": "datastore ro config.json<nil>", "/var/lib/stalwart": "data-1x", "/etc/stalwart/tls": "tls ro",
			"/etc/private-mail-relay": "relay ro", "/tmp": "temporary"},
	} {
		group := "initContainers"
		if name == "private-mail" {
			group = "containers"
		}
		if armed {
			want[maildrift.WriterDir] = maildrift.WriterVolume
			if name == "private-mail" {
				want[maildrift.WriterDir] += " ro"
			}
		}
		if found := mounts(t, mailContainer(t, objects, group, name)); !maps.Equal(found, want) {
			t.Errorf("%s mounts %v, want %v", name, found, want)
		}
	}
	server := mailContainer(t, objects, "containers", "private-mail")["image"]
	_, check := driftCheckPod(t, objects)
	if setup["image"] != server || check["image"] != server || !reflect.DeepEqual(check["args"], arguments) {
		t.Error("the setup, the server and the drift check are not of one image and one declaration")
	}
}

// retiredClaims are on Longhorn's V1 engine. Declared again, they would come back empty.
var retiredClaims = []string{"email-data-encrypted", "private-mail-data"}

// retiredClass is their class. No V2 volume can use it.
const retiredClass = "email-encrypted"

// The claim that the server uses must bind. The earlier one is retained, whole and
// unmounted: neither the deployment nor the daily backup takes it.
func TestTheEarlierClaimIsRetainedWithoutAPod(t *testing.T) {
	objects := render(t, overlay1x)
	for _, resource := range objects {
		if name := stringField(t, mapping(t, resource["metadata"]), "name"); resource["kind"] == "PersistentVolumeClaim" && slices.Contains(retiredClaims, name) {
			t.Errorf("production still declares %s", name)
		} else if resource["kind"] == "StorageClass" && name == retiredClass {
			t.Errorf("production still declares class %s", name)
		}
	}
	for name, waits := range map[string]bool{"email-data-encrypted-1x": true, "email-data-encrypted-v2": false} {
		claim := object(t, objects, "PersistentVolumeClaim", name)
		metadata := mapping(t, claim["metadata"])
		labels, _ := metadata["labels"].(map[string]any)
		if (labels["platform.devantler.tech/storage-stage"] == nil) != waits {
			t.Errorf("the deployment waits for %s: %v", name, !waits)
		}
		want := any("true")
		if waits {
			want = nil
		}
		if labels["velero.io/exclude-from-backup"] != want {
			t.Errorf("the backup leaves out %s: %v", name, labels["velero.io/exclude-from-backup"])
		}
		if mapping(t, metadata["annotations"])["kustomize.toolkit.fluxcd.io/prune"] != "disabled" {
			t.Errorf("%s is not retained", name)
		}
		if before := object(t, render(t, servingOverlay), "PersistentVolumeClaim", name); !reflect.DeepEqual(claim["spec"], before["spec"]) {
			t.Errorf("%s changed", name)
		}
	}
}

// The overlay adds the booking inputs and changes the server's Pod,
// the earlier claim's health and backup markers, and the drift check's arguments.
// It leaves out the retired claims and their class.
// The temporary writer, when armed, adds one backup exclusion to that Pod.
func TestThe1xOverlayChangesNothingElse(t *testing.T) {
	today, overlay := render(t, servingOverlay), render(t, overlay1x)
	if temporaryDriftWriter(t, overlay) {
		metadata := mapping(t, mailPodTemplate(t, overlay)["metadata"])
		annotations := mapping(t, metadata["annotations"])
		delete(annotations, excludedBackupVolumes)
		if len(annotations) == 0 {
			delete(metadata, "annotations")
		}
	}
	const selectionName = "private-mail-portal-booking-selection"
	selection := object(t, overlay, "Secret", selectionName)
	calendar := stringField(t, mapping(t, selection["stringData"]), "portal-booking-source-calendar")
	if mapping(t, selection["metadata"])["namespace"] != "private-mail" ||
		!strings.HasPrefix(calendar, "ENC[AES256_GCM,") {
		t.Fatal("the 1.x overlay must project the encrypted calendar selection into private mail")
	}
	proofs := 0
	overlay = slices.DeleteFunc(overlay, func(resource map[string]any) bool {
		name := stringField(t, mapping(t, resource["metadata"]), "name")
		if resource["kind"] == "ConfigMap" && strings.HasPrefix(name, "private-mail-portal-booking-proof-") {
			proofs++
			return true
		}
		return resource["kind"] == "Secret" && name == selectionName
	})
	if proofs != 1 {
		t.Fatal("the 1.x overlay must render exactly one working-hours proof")
	}
	today = slices.DeleteFunc(today, func(resource map[string]any) bool {
		name := stringField(t, mapping(t, resource["metadata"]), "name")
		return resource["kind"] == "PersistentVolumeClaim" && slices.Contains(retiredClaims, name) ||
			resource["kind"] == "StorageClass" && name == retiredClass
	})
	if len(today) != len(overlay) {
		t.Fatalf("the overlay has %d objects, want %d", len(overlay), len(today))
	}
	for i, want := range today {
		got := overlay[i]
		wantMetadata := mapping(t, want["metadata"])
		name := fmt.Sprint(want["kind"], "/", wantMetadata["name"])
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
		case "PersistentVolumeClaim/email-data-encrypted-1x", "PersistentVolumeClaim/email-data-encrypted-v2":
			delete(mapping(t, want["metadata"]), "labels")
			delete(mapping(t, got["metadata"]), "labels")
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the overlay changes %s", name)
		}
	}
}

// Both reviewed 1.x runtimes use the migrated store and its rollback fence.
func usesMigratedRuntime(arguments []any) bool {
	return slices.Contains(arguments, any("--runtime-version=1.2.1")) || slices.Contains(arguments, any("--runtime-version=1.3.2"))
}

// The server's version, its Pod and its image change together, in one revision.
func TestProductionSelectsOneServerGeneration(t *testing.T) {
	objects := render(t, productionInfrastructure)
	arguments, _ := mailContainer(t, objects, "initContainers", "configure")["args"].([]any)
	adopts := usesMigratedRuntime(arguments)
	if adopts != slices.Contains(arguments, any("--migrated-store")) {
		t.Fatal("a 1.x setup must refuse a volume without a migrated store")
	}
	image := stringField(t, mailContainer(t, objects, "containers", "private-mail"), "image")
	if adopts != strings.HasPrefix(image, image1x) {
		t.Fatalf("the Pod is of 1.x: %v, and its image is %s", adopts, image)
	}
	overlay := servingOverlay
	if adopts {
		// The store has moved, and the Pod migrates nothing. If a revert brings migrate back,
		// it keeps the served copy; with any one mark lost it keeps or refuses, and never
		// discards (TestAServedStoreIsNeverMigratedAgain).
		// So the rehearsed image no longer bounds which one may serve. This only asks for an
		// exact digest of the 1.x repository. That it was published and signed is for the
		// review and for the cluster's signature check.
		if !regexp.MustCompile(`^`+regexp.QuoteMeta(image1x)+`[0-9a-f]{64}$`).MatchString(image) || strings.HasSuffix(image, strings.Repeat("0", 64)) {
			t.Fatalf("production selects %s, which is not an exact 1.x digest", image)
		}
		overlay = overlay1x
	}
	expected := render(t, overlay)
	if adopts {
		setup := mailContainer(t, expected, "initContainers", "configure")
		setup["args"] = append(sequence(t, setup["args"]), bookkeeperEnrollmentArg)
	}
	if !reflect.DeepEqual(mailPod(t, objects)["initContainers"], mailPod(t, expected)["initContainers"]) {
		t.Fatal("production initializer differs from the overlay with its approved enrollment argument")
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

// removesTheMarkOf names the activation whose mark the 0.16.27 Pod removes, if any. It
// may name exactly one, in the one form that is compared whole.
func removesTheMarkOf(t *testing.T) string {
	t.Helper()
	script := sequence(t, mailContainer(t, render(t, servingOverlay), "initContainers", "select-mail-store")["args"])[0].(string)
	// Its own temporary file is the only one it removes otherwise.
	if !strings.Contains(script, "store-generation") && strings.Count(script, "rm ") == 1 {
		return ""
	}
	found := regexp.MustCompile(`= "retired ([a-z0-9-]+)" \]`).FindAllStringSubmatch(script, -1)
	if len(found) != 1 || strings.Count(script, "store-generation") != 1 || strings.Count(script, "retired ") != 1 {
		t.Fatal("the removal of a mark must name one activation")
	}
	return found[0][1]
}

// While 1.x serves, the 0.16.27 Pod that a revert would start must refuse the old store.
// The way back unmarks it in the change that stops 1.x, and nowhere else.
func TestThe016PodRefusesTheOldStoreWhile1xServes(t *testing.T) {
	arguments, _ := mailContainer(t, render(t, productionInfrastructure), "initContainers", "configure")["args"].([]any)
	if removed := removesTheMarkOf(t); removed != "" && usesMigratedRuntime(arguments) {
		t.Fatalf("a revert would start 0.16.27 on the store that %s retired", removed)
	}
}
