package main

import (
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestRustFSAdoptionOnlyReleasesItsHoldWithTheReviewedV2Patch(t *testing.T) {
	_, record := rustFSActivationFixture(t)
	release := rustFSServingFixture().release
	valueObject(release, "spec")["suspend"] = false
	record.ExplicitHelmSuspend = true
	desired := readRustFSAdoptionFixture(t)
	renderers := value(desired, "spec", "postRenderers").([]any)
	patches := value(renderers[0].(object), "kustomize", "patches").([]any)
	if len(patches) != 5 {
		t.Fatal("the current manifest must include the four existing patches and the V2 patch")
	}
	valueObject(release, "spec")["postRenderers"] = []any{
		object{"kustomize": object{"patches": slices.Delete(slices.Clone(patches), 3, 4)}},
	}
	var err error
	record.ReleaseSpec, err = rustFSReleaseSpecDigest(release)
	if err != nil {
		t.Fatal(err)
	}
	annotations := rustFSCopyAnnotations(release, record.Run, record.Source)
	annotations[fluxReconcileAnnotation] = "disabled"
	annotations["example.test/preserve"] = "yes"
	valueObject(release, "metadata")["annotations"] = annotations
	valueObject(release, "spec")["suspend"] = true
	changes, err := rustFSReleaseAdoptionChanges(release, desired, record)
	if err != nil || len(changes) != 5 ||
		text(changes[2], "path") != "/spec/postRenderers" || !reflect.DeepEqual(changes[2]["value"], renderers) ||
		text(changes[3], "value", "example.test/preserve") != "yes" ||
		value(changes[3], "value", fluxReconcileAnnotation) != nil || value(changes[3], "value", rustFSCopyOwner) != nil ||
		text(changes[4], "path") != "/spec/suspend" || changes[4]["value"] != false {
		t.Fatalf("the release change did not install the exact V2 patch and relinquish its owned hold: %v", err)
	}
	if value(release, "spec", "suspend") != true || text(release, "metadata", "annotations", fluxReconcileAnnotation) != "disabled" {
		t.Fatal("planning an adoption must not mutate the observed release")
	}
	for name, modify := range map[string]func(object){
		"wrong target claim": func(p object) {
			p["patch"] = strings.ReplaceAll(text(p, "patch"), "rustfs-data-v2", "rustfs-data")
		},
		"wrong selector": func(p object) {
			valueObject(p, "target")["name"] = ".*"
		},
		"extra patch scope": func(p object) {
			p["patch"] = text(p, "patch") + "  replicas: 0\n"
		},
	} {
		t.Run(name, func(t *testing.T) {
			altered := readRustFSAdoptionFixture(t)
			list := value(altered, "spec", "postRenderers").([]any)
			items := value(list[0].(object), "kustomize", "patches").([]any)
			modify(items[3].(object))
			if got, err := rustFSReleaseAdoptionChanges(release, altered, record); err == nil || len(got) != 0 {
				t.Fatal("the changed manifest must not release the pause")
			}
		})
	}
	altered := readRustFSAdoptionFixture(t)
	list := value(altered, "spec", "postRenderers").([]any)
	items := value(list[0].(object), "kustomize", "patches").([]any)
	items[1].(object)["patch"] = "different existing post-renderer"
	if got, err := rustFSReleaseAdoptionChanges(release, altered, record); err == nil || len(got) != 0 {
		t.Fatal("the existing post-renderers must be preserved exactly")
	}
	annotations[rustFSCopyOwner] = "foreign"
	if got, err := rustFSReleaseAdoptionChanges(release, desired, record); err == nil || len(got) != 0 {
		t.Fatal("the release for a different owner must be left alone")
	}
}

func readRustFSAdoptionFixture(t *testing.T) object {
	t.Helper()
	raw, err := os.ReadFile("../../k8s/bases/infrastructure/substrate/helm-release-control-plane.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var release object
	if err := yaml.UnmarshalStrict(raw, &release); err != nil {
		t.Fatal(err)
	}
	return release
}

func TestRustFSAdoptionEntryPointRequiresTheProtectedMainDispatch(t *testing.T) {
	const helper = "PLATFORM_TEST_RUSTFS_ADOPTION_MAIN"
	if os.Getenv(helper) == "1" {
		os.Args = os.Args[:1]
		main()
		return
	}
	for name, confirm := range map[string]string{
		"typed cutover run":    "adopt-rustfs-v2:99887766",
		"staging confirmation": "stage-rustfs-v2:99887766",
	} {
		t.Run(name, func(t *testing.T) {
			env := dispatchFixture()
			env["LONGHORN_V2_OPERATION"], env["LONGHORN_V2_NODE"] = rustFSAdoptionOperation, ""
			env["LONGHORN_V2_DATABASE"], env["LONGHORN_V2_CONFIRM"] = "", confirm
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRustFSAdoptionEntryPointRequiresTheProtectedMainDispatch$")
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), helper+"=1")
			for key, val := range env {
				cmd.Env = append(cmd.Env, key+"="+val)
			}
			output, err := cmd.CombinedOutput()
			expected := errRustFSCopy.Error()
			if name == "typed cutover run" {
				expected = "Reviewed capacity configuration is unreadable."
			}
			if err == nil || strings.TrimSpace(string(output)) != expected {
				t.Fatalf("the executable did not enforce the confirmed handback: %v: %s", err, output)
			}
		})
	}
}
