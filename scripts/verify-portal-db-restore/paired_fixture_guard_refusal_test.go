package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

// A refused rehearsal is not repeated the same day, so its log has to say
// which object stopped the guard and whether that object was read at all.
func TestGuardRefusalNamesTheCheckThatStoppedIt(t *testing.T) {
	const identityProviderKey = "deployments.apps/accounts-restore"
	const policy = "ciliumnetworkpolicies.cilium.io/fixture-identity-egress"
	bumpVersion := func(resource object) { resource["metadata"].(object)["resourceVersion"] = "999" }
	for name, trial := range map[string]struct {
		failRead string
		edit     func(held, identity map[string]object, pod object)
		want     string
	}{
		"identity service read failed":  {failRead: "services/accounts-restore", want: "identity-service-read"},
		"identity cluster read failed":  {failRead: "clusters.postgresql.cnpg.io/identity-restore", want: "identity-restore-read"},
		"identity provider read failed": {failRead: "deployments.apps/accounts-restore", want: "identity-deployment-read"},
		"identity service updated": {want: "identity-service-changed", edit: func(held, _ map[string]object, _ object) {
			bumpVersion(held[identityServiceKey])
		}},
		"portal service updated": {want: "portal-service-changed", edit: func(held, _ map[string]object, _ object) {
			bumpVersion(held[portalServiceKey])
		}},
		"provider policy edited": {want: "identity-policy", edit: func(_, identity map[string]object, _ object) {
			identity[policy]["metadata"].(object)["generation"] = 2
		}},
		"provider deployment edited": {want: "identity-deployment", edit: func(_, identity map[string]object, _ object) {
			identity[identityProviderKey]["metadata"].(object)["generation"] = 2
		}},
		"provider out of service": {want: "identity-not-available", edit: func(_, identity map[string]object, _ object) {
			identity[identityProviderKey]["status"].(object)["readyReplicas"] = 0
		}},
		"provider pod not ready": {want: "fixture-identity-pod", edit: func(_, _ map[string]object, pod object) {
			value(pod, "status", "containerStatuses").([]any)[0].(object)["ready"] = false
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			f, root, material := fixtureIdentityStartTest(t, dir)
			identity, resources, pod := readyFixtureTestIdentity(t, f)
			input := pairedFixtureIdentityInput{
				Identity: identity, Import: guardFixtureImportReceipt(t, dir, root, identity, material),
			}
			if trial.edit != nil {
				trial.edit(f.resources, resources, pod)
			}
			observe := f.client.command
			f.client.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				if slices.Contains(args, "create") {
					t.Fatal("a refused guard start wrote to the restore")
				}
				if at := slices.Index(args, "get"); at >= 0 && len(args) > at+2 {
					switch key := args[at+1] + "/" + args[at+2]; {
					case key == trial.failRead:
						return nil, errors.New("fictional read failure")
					case args[at+1] == "pods":
						return json.Marshal(object{"items": []object{pod}})
					case resources[key] != nil:
						return json.Marshal(resources[key])
					}
				}
				return observe(ctx, args, payload)
			}
			_, err := f.client.startPairedFixtureGuard(identity.Binding.Run, input, root)
			if want := (refusal{"fixture-guard-provider-binding/" + trial.want}); err != want {
				t.Fatalf("got %v, want %v", err, want)
			}
		})
	}
}
