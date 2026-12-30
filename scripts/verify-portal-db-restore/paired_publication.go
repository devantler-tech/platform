package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const (
	pairedPublisherRepo = "devantler-tech/business-site"
	pairedPublisherID   = 1409101115
	pairedPublishPath   = ".github/workflows/publish-runtime.yaml"
	pairedCIPath        = ".github/workflows/ci.yaml"
	pairedSigningIssuer = "https://token.actions.githubusercontent.com"
	pairedReadLimit     = 256 << 10
)

var pairedReleaseVersion = regexp.MustCompile(`^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}$`)
var pairedOCIDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var pairedCIAttempt = regexp.MustCompile(`^[1-9][0-9]{0,5}$`)

type pairedPublication struct {
	SourceRevision   string `json:"sourceRevision"`
	Version          string `json:"version"`
	Image            string `json:"image"`
	Manifests        string `json:"manifests"`
	CIRunID          string `json:"ciRunId"`
	PublicationRunID string `json:"publicationRunId"`
	Publisher        string `json:"publisherIdentity"`
}

// Find the signed release pair without a cross-repository Actions token.
// The version tag is only a discovery reference. Use the digests verified at
// the approved source and public GitHub run metadata for the fixture.
func verifyPairedPublication(version, source string, api func(string) ([]byte, error), cosign func(...string) ([]byte, error)) (pairedPublication, error) {
	if !pairedReleaseVersion.MatchString(version) || !commit.MatchString(source) {
		return pairedPublication{}, refusal{"release-input"}
	}
	tag := "v" + version
	// Read the Git objects: the commits API also lists every changed file, so a
	// large release would exceed the read limit.
	tagRef := pairedPublicationObject(api, "git/ref/tags/"+tag)
	if str(tagRef, "ref") != "refs/tags/"+tag || str(tagRef, "object", "type") != "commit" || str(tagRef, "object", "sha") != source {
		return pairedPublication{}, refusal{"signed-source"}
	}
	signed := pairedPublicationObject(api, "git/commits/"+source)
	if str(signed, "sha") != source || value(signed, "verification", "verified") != true {
		return pairedPublication{}, refusal{"signed-source"}
	}
	runs := pairedPublicationObject(api, "actions/workflows/publish-runtime.yaml/runs?event=release&branch="+tag+"&status=success&per_page=2")
	list, _ := runs["workflow_runs"].([]any)
	if len(list) != 1 || value(runs, "total_count") != float64(1) {
		return pairedPublication{}, refusal{"publication-run"}
	}
	release, _ := list[0].(object)
	releaseID := pairedPublicationNumber(release, "id")
	if releaseID == "" || !matchesPairedPublicationRun(release, source, tag, "release", pairedPublishPath, "1") {
		return pairedPublication{}, refusal{"publication-run"}
	}
	workflow := pairedPublisherRepo + "/" + pairedPublishPath + "@refs/tags/" + tag
	signer := "https://github.com/" + workflow
	args := []string{
		"verify", "--certificate-identity", signer, "--certificate-oidc-issuer", pairedSigningIssuer,
		"-a", "devantler.repository=" + pairedPublisherRepo, "-a", "devantler.source-sha=" + source,
		"-a", "devantler.source-ref=" + tag, "-a", "devantler.version=" + version,
		"-a", "devantler.run-id=" + releaseID, "-a", "devantler.run-attempt=1", "-a", "devantler.workflow-ref=" + workflow,
		"-a", "devantler.public-profile=production-template",
		"-a", "devantler.image-producer=https://github.com/" + pairedPublisherRepo + "/" + pairedCIPath + "@refs/heads/main",
	}
	refs, err := discoverPairedPublication(cosign, args, version)
	if err != nil {
		return pairedPublication{}, refusal{"signed-release-tag"}
	}
	ciEndpoint := "actions/runs/" + refs.ciRun
	// The receipt's signed attempt must still be current and independently
	// resolvable as a successful original push.
	for _, endpoint := range []string{ciEndpoint, ciEndpoint + "/attempts/" + refs.ciAttempt} {
		ci := pairedPublicationObject(api, endpoint)
		if pairedPublicationNumber(ci, "id") != refs.ciRun ||
			!matchesPairedPublicationRun(ci, source, "main", "push", pairedCIPath, refs.ciAttempt) {
			return pairedPublication{}, refusal{"source-ci"}
		}
	}
	args = append(args,
		"-a", "devantler.ci-run-id="+refs.ciRun, "-a", "devantler.ci-run-attempt="+refs.ciAttempt,
		"-a", "devantler.image-digest="+refs.image,
		"-a", "devantler.manifests-digest="+refs.manifests, "-a", "devantler.public-digest="+refs.public)
	const repository = "ghcr.io/" + pairedPublisherRepo
	result := pairedPublication{
		SourceRevision: source, Version: version, Publisher: signer, CIRunID: refs.ciRun, PublicationRunID: releaseID,
		Image: repository + "@" + refs.image, Manifests: repository + "/manifests@" + refs.manifests,
	}
	for _, ref := range []string{result.Image, result.Manifests} {
		_, expected, _ := strings.Cut(ref, "@")
		signatures, digest := pairedPublicationSignatures(cosign, args, ref)
		if len(signatures) == 0 || digest != expected {
			return pairedPublication{}, refusal{"immutable-subjects"}
		}
	}
	return result, nil
}

type pairedPublicationRefs struct{ image, manifests, public, ciRun, ciAttempt string }

func discoverPairedPublication(cosign func(...string) ([]byte, error), args []string, version string) (pairedPublicationRefs, error) {
	signatures, digest := pairedPublicationSignatures(cosign, args, "ghcr.io/"+pairedPublisherRepo+":"+version)
	var refs pairedPublicationRefs
	for index, signed := range signatures {
		candidate := pairedPublicationRefs{
			image: str(signed, "optional", "devantler.image-digest"), manifests: str(signed, "optional", "devantler.manifests-digest"),
			public: str(signed, "optional", "devantler.public-digest"), ciRun: str(signed, "optional", "devantler.ci-run-id"),
			ciAttempt: str(signed, "optional", "devantler.ci-run-attempt"),
		}
		if candidate.image != digest || !pairedOCIDigest.MatchString(candidate.manifests) ||
			!pairedReplaySHA256.MatchString(candidate.public) || !digits.MatchString(candidate.ciRun) || len(candidate.ciRun) > 15 ||
			!pairedCIAttempt.MatchString(candidate.ciAttempt) || index > 0 && candidate != refs {
			return pairedPublicationRefs{}, errRefused
		}
		refs = candidate
	}
	if len(signatures) == 0 {
		return pairedPublicationRefs{}, errRefused
	}
	return refs, nil
}

func pairedPublicationSignatures(cosign func(...string) ([]byte, error), args []string, ref string) ([]object, string) {
	raw, err := cosign(append(args, ref)...)
	var signatures []object
	if err != nil || len(raw) > pairedReadLimit || json.Unmarshal(raw, &signatures) != nil || len(signatures) == 0 {
		return nil, ""
	}
	digest := str(signatures[0], "critical", "image", "docker-manifest-digest")
	if !pairedOCIDigest.MatchString(digest) {
		return nil, ""
	}
	for _, signed := range signatures {
		if str(signed, "critical", "image", "docker-manifest-digest") != digest {
			return nil, ""
		}
	}
	return signatures, digest
}

func pairedPublicationObject(api func(string) ([]byte, error), endpoint string) object {
	raw, err := api(endpoint)
	var result object
	if err != nil || len(raw) > pairedReadLimit || json.Unmarshal(raw, &result) != nil {
		return nil
	}
	return result
}

func pairedPublicationNumber(o object, key string) string {
	raw, _ := value(o, key).(float64)
	if raw < 1 || raw >= 1e15 || raw != float64(int64(raw)) {
		return ""
	}
	return strconv.FormatInt(int64(raw), 10)
}

func matchesPairedPublicationRun(run object, source, ref, event, path, attempt string) bool {
	return str(run, "head_sha") == source && str(run, "head_branch") == ref && str(run, "event") == event &&
		str(run, "path") == path && pairedPublicationNumber(run, "run_attempt") == attempt && str(run, "status") == "completed" &&
		str(run, "conclusion") == "success" && value(run, "repository", "id") == float64(pairedPublisherID) &&
		value(run, "head_repository", "id") == float64(pairedPublisherID)
}

func readPairedPublicGitHub(ctx context.Context, endpoint string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+pairedPublisherRepo+"/"+endpoint, nil)
	if err != nil {
		return nil, errRefused
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	httpClient := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, errRefused
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, errRefused
	}
	return io.ReadAll(io.LimitReader(response.Body, pairedReadLimit+1))
}
