package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const (
	kubescapeVerifierPackage   = "devantler-tech/platform-kubescape-storage"
	kubescapeVerifierPublisher = ".github/workflows/publish-kubescape-storage-hotfix.yaml"
	kubescapeVerifierPatch     = ".github/kubescape/storage-replay.patch"
	kubescapeIndexMediaType    = "application/vnd.oci.image.index.v1+json"
	kubescapeManifestMediaType = "application/vnd.oci.image.manifest.v1+json"
	kubescapeRegistryPath      = "https://ghcr.io/v2/" + kubescapeVerifierPackage + "/manifests/"
	kubescapeRegistryToken     = "https://ghcr.io/token?service=ghcr.io&scope=repository%3Adevantler-tech%2Fplatform-kubescape-storage%3Apull"
)

var errKubescapeVerifierRelease = errors.New("the public Kubescape verifier image is not verified for the reviewed publisher revision")

func resolveKubescapeVerifier(ctx context.Context, run command, httpClient *http.Client, current, publisher, digest string) (kubescapeVerifierRelease, error) {
	var zero kubescapeVerifierRelease
	if !benchmarkSourcePattern.MatchString(current) || !benchmarkSourcePattern.MatchString(publisher) || !validFleetDMAppliedDigest(digest) {
		return zero, errKubescapeVerifierRelease
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	comparison := "repos/devantler-tech/platform/compare/" + publisher + "..." + current + "?per_page=1"
	status, err := run(ctx, nil, "gh", "api", comparison, "--jq", ".status")
	if err != nil || (strings.TrimSpace(string(status)) != "ahead" && strings.TrimSpace(string(status)) != "identical") {
		return zero, errKubescapeVerifierRelease
	}
	for _, path := range [...]string{kubescapeVerifierPublisher, kubescapeVerifierPatch} {
		local, err := run(ctx, nil, "git", "rev-parse", "--verify", current+":"+path)
		blob := strings.TrimSpace(string(local))
		if err != nil || !benchmarkSourcePattern.MatchString(blob) {
			return zero, errKubescapeVerifierRelease
		}
		actual, err := run(ctx, nil, "gh", "api", "repos/devantler-tech/platform/contents/"+path+"?ref="+publisher, "--jq", ".sha")
		if err != nil || strings.TrimSpace(string(actual)) != blob {
			return zero, errKubescapeVerifierRelease
		}
	}
	image := kubescapeVerifierRepository + digest
	identity := "https://github.com/devantler-tech/platform/" + kubescapeVerifierPublisher + "@refs/heads/main"
	if _, err := run(ctx, nil, "cosign", "verify", "--certificate-identity", identity,
		"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com",
		"--certificate-github-workflow-sha", publisher, image); err != nil {
		return zero, errKubescapeVerifierRelease
	}
	child, err := readPublicKubescapeVerifierChild(ctx, httpClient, digest)
	if err != nil {
		return zero, err
	}
	return kubescapeVerifierRelease{Source: publisher, Index: digest, Manifest: child}, nil
}

func readPublicKubescapeVerifierChild(ctx context.Context, client *http.Client, digest string) (string, error) {
	// The isolated verifier has no pull Secret. Check that the actual signed
	// index and its runnable child can both be fetched with an anonymous token.
	raw, err := fetchKubescapeRegistry(ctx, client, kubescapeRegistryToken, "application/json", "")
	var auth struct {
		Token string `json:"token"`
	}
	if err != nil || strictjson.Validate(raw, map[string][]string{"": {"token"}}) != nil ||
		json.Unmarshal(raw, &auth) != nil || auth.Token == "" || strings.ContainsAny(auth.Token, " \t\r\n") {
		return "", errKubescapeVerifierRelease
	}
	index, err := fetchKubescapeRegistry(ctx, client, kubescapeRegistryPath+digest, kubescapeIndexMediaType, auth.Token)
	if err != nil || !kubescapeManifestDigestMatches(index, digest) {
		return "", errKubescapeVerifierRelease
	}
	child, err := kubescapeAMD64Verifier(index)
	if err != nil {
		return "", err
	}
	raw, err = fetchKubescapeRegistry(ctx, client, kubescapeRegistryPath+child, kubescapeManifestMediaType, auth.Token)
	if err != nil || !kubescapeManifestDigestMatches(raw, child) {
		return "", errKubescapeVerifierRelease
	}
	return child, nil
}

func fetchKubescapeRegistry(ctx context.Context, transport *http.Client, url, accept, token string) ([]byte, error) {
	client := *transport
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, errKubescapeVerifierRelease
	}
	req.Header.Set("Accept", accept)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, errKubescapeVerifierRelease
	}
	defer func() { _ = res.Body.Close() }()
	const limit = 128 << 10
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || res.StatusCode != http.StatusOK || len(raw) == 0 || len(raw) > limit {
		return nil, errKubescapeVerifierRelease
	}
	return raw, nil
}

func kubescapeManifestDigestMatches(raw []byte, digest string) bool {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) == digest
}

func kubescapeAMD64Verifier(raw []byte) (string, error) {
	var index struct {
		SchemaVersion int    `json:"schemaVersion"`
		MediaType     string `json:"mediaType"`
		Manifests     []struct {
			Digest    string `json:"digest"`
			MediaType string `json:"mediaType"`
			Size      int    `json:"size"`
			Platform  struct {
				OS, Architecture, Variant string
			} `json:"platform"`
		} `json:"manifests"`
	}
	fields := map[string][]string{
		"": {"schemaVersion", "mediaType", "manifests"}, "manifests[]": {"digest", "mediaType", "size", "platform"},
		"manifests[].platform": {"os", "architecture", "variant"},
	}
	if strictjson.Validate(raw, fields) != nil || json.Unmarshal(raw, &index) != nil ||
		index.SchemaVersion != 2 || index.MediaType != kubescapeIndexMediaType {
		return "", errKubescapeVerifierRelease
	}
	var selected string
	for _, member := range index.Manifests {
		if member.Platform.OS != "linux" || member.Platform.Architecture != "amd64" {
			continue
		}
		if selected != "" || member.Platform.Variant != "" || member.MediaType != kubescapeManifestMediaType ||
			member.Size < 1 || !validFleetDMAppliedDigest(member.Digest) {
			return "", errKubescapeVerifierRelease
		}
		selected = member.Digest
	}
	if selected == "" {
		return "", errKubescapeVerifierRelease
	}
	return selected, nil
}
