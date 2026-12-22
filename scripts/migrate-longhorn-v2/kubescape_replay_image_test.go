package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

type kubescapeRegistryFixture func(*http.Request) (*http.Response, error)

func (f kubescapeRegistryFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestKubescapeReplayVerifiesTheReviewedPublisherAndAnonymousImage(t *testing.T) {
	const manifest = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`
	child := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(manifest)))
	descriptor := fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":%d,"platform":{"os":"linux","architecture":"amd64"}}`,
		kubescapeManifestMediaType, child, len(manifest))
	source, publisher, blob := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	for _, trial := range []struct {
		name        string
		change      string
		shouldAdmit bool
	}{
		{name: "signed index and unique accessible verifier", shouldAdmit: true},
		{name: "signed from a different workflow revision", change: "signature"},
		{name: "publisher did not build the current replay patch", change: "blob"},
		{name: "publisher diverged from current main", change: "history"},
		{name: "ambiguous platform entries", change: "duplicate"},
		{name: "an image payload differs from the signed index", change: "child"},
		{name: "registry attempts cross-host redirect", change: "redirect"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			descriptors := descriptor
			if trial.change == "duplicate" {
				descriptors += "," + descriptor
			}
			index := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[%s]}`, kubescapeIndexMediaType, descriptors)
			digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(index)))
			var signed, checkedChild bool
			run := func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if len(data) != 0 {
					t.Fatal("artifact verification must only read")
				}
				target := ""
				switch {
				case program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/compare/" + publisher + "..." + source + "?per_page=1", "--jq", ".status"}):
					target = "ahead"
					if trial.change == "history" {
						target = "diverged"
					}
				case program == "git" && len(args) == 3 && slices.Equal(args[:2], []string{"rev-parse", "--verify"}):
					target = blob
				case program == "gh" && len(args) == 4 && strings.HasPrefix(args[1], "repos/devantler-tech/platform/contents/"):
					target = blob
					if trial.change == "blob" && strings.Contains(args[1], kubescapeVerifierPatch) {
						target = strings.Repeat("d", 40)
					}
				case program == "cosign":
					identity := "https://github.com/devantler-tech/platform/" + kubescapeVerifierPublisher + "@refs/heads/main"
					if !slices.Equal(args, []string{"verify", "--certificate-identity", identity, "--certificate-oidc-issuer",
						"https://token.actions.githubusercontent.com", "--certificate-github-workflow-sha", publisher, kubescapeVerifierRepository + digest}) {
						t.Fatal("Cosign did not bind the exact publication revision and signed index")
					}
					signed = true
					if trial.change == "signature" {
						return nil, errors.New("certificate workflow revision mismatch")
					}
				default:
					t.Fatalf("unexpected %s command", program)
				}
				return []byte(target), nil
			}
			client := &http.Client{Transport: kubescapeRegistryFixture(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "ghcr.io" || req.URL.Scheme != "https" || req.Method != http.MethodGet || !signed {
					t.Fatal("unverified image or unscoped registry request")
				}
				status, body, header := http.StatusOK, "", http.Header{}
				switch req.URL.String() {
				case "https://ghcr.io/token?service=ghcr.io&scope=repository%3Adevantler-tech%2Fplatform-kubescape-storage%3Apull":
					if req.Header.Get("Authorization") != "" {
						t.Fatal("public access check supplied existing credentials")
					}
					body = `{"token":"anonymous-pull-token"}`
				case kubescapeRegistryPath + digest:
					body = index
					if trial.change == "redirect" {
						status = http.StatusFound
						header.Set("Location", "https://unrelated.example.test")
					}
				case kubescapeRegistryPath + child:
					checkedChild = true
					body = manifest
					if trial.change == "child" {
						body += " "
					}
				default:
					t.Fatal("unscoped manifest request")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: header}, nil
			})}
			release, err := resolveKubescapeVerifier(t.Context(), run, client, source, publisher, digest)
			if (err == nil) != trial.shouldAdmit || err == nil && (!checkedChild || release.Index != digest || release.Manifest != child || release.Source != publisher) {
				t.Fatalf("release admitted=%t want=%t err=%v", err == nil, trial.shouldAdmit, err)
			}
		})
	}
}

func TestKubescapeReplayDispatchRequiresBoundInputsAndTypedConfirmation(t *testing.T) {
	input := "83882:" + strings.Repeat("a", 40) + ":sha256:" + strings.Repeat("b", 64)
	proof := strings.Repeat("c", 64)
	for _, trial := range []struct {
		operation, binding, confirmation string
		want                             bool
	}{
		{observeKubescapeReplayOperation, input, observeKubescapeReplayOperation, true},
		{kubescapeReplayRestoreOperation, input, kubescapeReplayRestoreOperation + ":" + proof, true},
		{kubescapeReplayRestoreOperation, input, observeKubescapeReplayOperation, false},
		{kubescapeReplayRestoreOperation, input + ":extra", kubescapeReplayRestoreOperation + ":" + proof, false},
		{observeKubescapeReplayOperation, strings.Replace(input, "83882", "83881", 1), observeKubescapeReplayOperation, false},
	} {
		env := nativeSeedDispatch()
		env["GITHUB_RUN_ID"] = "83881"
		env["LONGHORN_V2_OPERATION"], env["LONGHORN_KUBESCAPE_REPLAY_BINDING"], env["LONGHORN_V2_CONFIRM"] =
			trial.operation, trial.binding, trial.confirmation
		binding, err := authorizeKubescapeReplayDispatch(func(key string) string { return env[key] })
		if (err == nil) != trial.want || err == nil && (binding.WitnessRun != "83882" || !validFleetDMAppliedDigest(binding.Index)) {
			t.Fatalf("dispatch accepted=%t want=%t", err == nil, trial.want)
		}
	}
}
