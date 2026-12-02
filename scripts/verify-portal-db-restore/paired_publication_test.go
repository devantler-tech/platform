package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

const publicationSource = "a62a6e701173890d92d2a5f0fd2e1d9aa19d6413"

func TestPairedPublicationVerifiesBothExactSubjects(t *testing.T) {
	api, verify, calls := pairedPublicationFixture(t, "")
	result, err := verifyPairedPublication("3.47.0", publicationSource, api, verify)
	if err != nil || result.SourceRevision != publicationSource ||
		result.Image != "ghcr.io/devantler-tech/business-site@sha256:"+strings.Repeat("a", 64) ||
		!slices.Equal(*calls, []string{"tag", "image", "manifests"}) {
		t.Fatalf("unexpected verified publication: %+v, %v, %v", result, err, *calls)
	}
}

func TestPairedPublicationRefusesInconsistentEvidence(t *testing.T) {
	for _, test := range []struct {
		fault string
		count int
	}{
		{"unsigned tag", 0}, {"wrong signed source", 0}, {"duplicate release run", 0}, {"rerelease attempt", 0},
		{"foreign manifests digest", 1}, {"ambiguous OCI tag", 1}, {"tag image digest drift", 1}, {"failed CI", 1},
		{"signature denied", 1}, {"different signed image", 2}, {"different signed manifests", 3},
	} {
		t.Run(test.fault, func(t *testing.T) {
			api, verify, calls := pairedPublicationFixture(t, test.fault)
			result, err := verifyPairedPublication("3.47.0", publicationSource, api, verify)
			var rejected refusal
			if !errors.As(err, &rejected) || rejected.phase == "" || result.Image != "" || len(*calls) != test.count {
				t.Fatalf("unverified release was accepted: %+v, %v, %v", result, err, *calls)
			}
		})
	}
}

func pairedPublicationFixture(t *testing.T, fault string) (func(string) ([]byte, error), func(...string) ([]byte, error), *[]string) {
	t.Helper()
	const repo = "devantler-tech/business-site"
	const signer = "https://github.com/" + repo + "/.github/workflows/publish-runtime.yaml@refs/tags/v3.47.0"
	image := "sha256:" + strings.Repeat("a", 64)
	manifests := "sha256:" + strings.Repeat("b", 64)
	public := strings.Repeat("c", 64)
	altered := "sha256:" + strings.Repeat("d", 64)
	api := func(endpoint string) ([]byte, error) {
		switch endpoint {
		case "commits/tags/v3.47.0":
			source := publicationSource
			if fault == "wrong signed source" {
				source = strings.Repeat("d", 40)
			}
			return json.Marshal(object{"sha": source, "commit": object{"verification": object{"verified": fault != "unsigned tag"}}})
		case "actions/workflows/publish-runtime.yaml/runs?event=release&branch=v3.47.0&status=success&per_page=2":
			run := publicationRun(5678, "release", "v3.47.0", "publish-runtime.yaml")
			if fault == "rerelease attempt" {
				run["run_attempt"] = 2
			}
			total := 1
			if fault == "duplicate release run" {
				total = 2
			}
			return json.Marshal(object{"total_count": total, "workflow_runs": []object{run}})
		case "actions/runs/1234":
			run := publicationRun(1234, "push", "main", "ci.yaml")
			if fault == "failed CI" {
				run["conclusion"] = "failure"
			}
			return json.Marshal(run)
		default:
			t.Fatalf("unexpected GitHub API endpoint %q", endpoint)
			return nil, errRefused
		}
	}
	var verified []string
	verify := func(args ...string) ([]byte, error) {
		ref := args[len(args)-1]
		_, digest, _ := strings.Cut(ref, "@")
		subject := "tag"
		switch ref {
		case "ghcr.io/" + repo + "/manifests@" + manifests:
			subject = "manifests"
		case "ghcr.io/" + repo + "@" + image:
			subject = "image"
		case "ghcr.io/" + repo + ":3.47.0":
			digest = image
		default:
			t.Fatalf("unexpected signature subject %q", ref)
		}
		verified = append(verified, subject)
		if !slices.Contains(args, signer) || !slices.Contains(args, "devantler.source-sha="+publicationSource) ||
			!slices.Contains(args, "devantler.run-id=5678") || !slices.Contains(args, "devantler.ci-run-attempt=1") {
			t.Fatal("signature check did not bind the exact release and original workflow")
		}
		if subject != "tag" && !slices.Contains(args, "devantler.manifests-digest="+manifests) {
			t.Fatal("immutable signature check did not bind the publication pair")
		}
		if fault == "signature denied" {
			return nil, errRefused
		}
		if fault == "different signed "+subject || fault == "tag image digest drift" && subject == "tag" {
			digest = altered
		}
		claims := object{
			"devantler.image-digest": image, "devantler.manifests-digest": manifests,
			"devantler.ci-run-id": "1234", "devantler.public-digest": public,
		}
		if fault == "foreign manifests digest" {
			claims["devantler.manifests-digest"] = "ghcr.io/untrusted/manifests@" + manifests
		}
		signature := object{
			"critical": object{"identity": object{"docker-reference": "ghcr.io/" + repo}, "image": object{"docker-manifest-digest": digest}},
			"optional": claims,
		}
		results := []object{signature}
		if fault == "ambiguous OCI tag" {
			results = append(results, object{"critical": signature["critical"], "optional": object{
				"devantler.image-digest": image, "devantler.manifests-digest": altered,
				"devantler.ci-run-id": "1234", "devantler.public-digest": public,
			}})
		}
		return json.Marshal(results)
	}
	return api, verify, &verified
}

func publicationRun(id int, event, branch, workflow string) object {
	repo := object{"id": 1409101115, "full_name": "devantler-tech/business-site"}
	return object{"id": id, "head_sha": publicationSource, "event": event, "path": ".github/workflows/" + workflow, "head_branch": branch,
		"run_attempt": 1, "status": "completed", "conclusion": "success", "repository": repo, "head_repository": repo}
}
