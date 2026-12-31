package main

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
)

const runtimePlatformV1DisabledPublication = "platform-v1-disabled"
const runtimePlatformV2OnlyPublication = "platform-v2-only"
const runtimeLonghornRelease = "k8s/providers/hetzner/infrastructure/controllers/longhorn/helm-release.yaml"

func runtimePublicationV1Shutdown(ctx context.Context, binding runtimePublicationBinding) error {
	if binding.Kind != "queue" {
		return errRuntimePublication
	}
	raw, err := inventoryExecuteCommand(ctx, "git", "diff", "--name-only", "--no-renames", binding.Base, binding.Candidate, "--")
	if err != nil || strings.TrimSpace(string(raw)) != runtimeLonghornRelease {
		return errRuntimePublication
	}
	if _, err := inventoryExecuteCommand(ctx, "git", "diff", "--quiet", "HEAD", "--", "k8s/", "ksail.prod.yaml", "ksail.yaml", "talos/", "talos-local/", ".sops.yaml", ".gitignore"); err != nil {
		return errRuntimePublication
	}
	untracked, err := inventoryExecuteCommand(ctx, "git", "ls-files", "--others", "--", "k8s/")
	if err != nil || len(untracked) != 0 {
		return errRuntimePublication
	}
	before, err := inventoryExecuteCommand(ctx, "git", "show", binding.Base+":"+runtimeLonghornRelease)
	if err != nil {
		return errRuntimePublication
	}
	after, err := os.ReadFile(runtimeLonghornRelease)
	if err != nil || !runtimePublicationV1ShutdownChange(before, after) {
		return errRuntimePublication
	}
	return nil
}

func runtimePublicationV1ShutdownChange(before, after []byte) bool {
	oldYAML, oldErr := runtimeSingleYAML(before)
	newYAML, newErr := runtimeSingleYAML(after)
	var old, next object
	if oldErr != nil || newErr != nil || json.Unmarshal(oldYAML, &old) != nil || json.Unmarshal(newYAML, &next) != nil {
		return false
	}
	settings := valueObject(old, "spec", "values", "defaultSettings")
	if settings["v1DataEngine"] != true || settings["v2DataEngine"] != true {
		return false
	}
	settings["v1DataEngine"] = false
	return reflect.DeepEqual(old, next)
}
