// observe-kagent-identities reads the exact Agent identities used to provision shared memory.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	sourcePath = "/apis/source.toolkit.fluxcd.io/v1/namespaces/flux-system/ocirepositories/flux-system"
	ownerPath  = "/apis/kustomize.toolkit.fluxcd.io/v1/namespaces/flux-system/kustomizations/infrastructure"
	agentsPath = "/apis/api.kagent.dev/v1alpha3/namespaces/agentic-engineer/agents?limit=100"
)

var (
	artifactPattern = regexp.MustCompile(`^latest@sha256:[0-9a-f]{64}$`)
	revisionPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	commitPattern   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	namePattern     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	uidPattern      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

type readFunc func(context.Context, string) ([]byte, error)

type condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	ObservedGeneration int64  `json:"observedGeneration"`
}

type resource struct {
	Metadata struct {
		Name       string            `json:"name"`
		Namespace  string            `json:"namespace"`
		UID        string            `json:"uid"`
		Generation int64             `json:"generation"`
		Labels     map[string]string `json:"labels"`
	} `json:"metadata"`
	Status struct {
		ObservedGeneration       int64       `json:"observedGeneration"`
		Conditions               []condition `json:"conditions"`
		LastAppliedRevision      string      `json:"lastAppliedRevision"`
		LastAttemptedRevision    string      `json:"lastAttemptedRevision"`
		DesiredRevision          string      `json:"desiredRevision"`
		LatestSuccessfulRevision string      `json:"latestSuccessfulRevision"`
		Artifact                 struct {
			Revision string `json:"revision"`
		} `json:"artifact"`
		Inventory struct {
			Entries []struct {
				ID      string `json:"id"`
				Version string `json:"v"`
			} `json:"entries"`
		} `json:"inventory"`
	} `json:"status"`
}

func (r resource) currentCondition(kind string) bool {
	if r.Metadata.Generation < 1 || r.Status.ObservedGeneration != r.Metadata.Generation {
		return false
	}
	matches := 0
	for _, current := range r.Status.Conditions {
		if current.Type == kind {
			if current.Status != "True" || current.ObservedGeneration != r.Metadata.Generation {
				return false
			}
			matches++
		}
	}
	return matches == 1
}

type agentBinding struct {
	Namespace string `json:"namespace"`
	Agent     string `json:"agent"`
	UID       string `json:"uid"`
	Revision  string `json:"revision"`
}

type snapshot struct {
	SourceSHA string         `json:"source_sha"`
	Revision  string         `json:"flux_artifact_revision"`
	Agents    []agentBinding `json:"agents"`
}

type deployment struct {
	revision string
	agents   map[string]bool
}

func verifiedDeployment(ctx context.Context, read readFunc) (deployment, error) {
	raw, err := read(ctx, sourcePath)
	var source resource
	if err != nil || json.Unmarshal(raw, &source) != nil || !source.currentCondition("Ready") ||
		!source.currentCondition("SourceVerified") || !artifactPattern.MatchString(source.Status.Artifact.Revision) {
		return deployment{}, errors.New("the Flux source is not current and verified")
	}
	revision := source.Status.Artifact.Revision
	raw, err = read(ctx, ownerPath)
	var owner resource
	if err != nil || json.Unmarshal(raw, &owner) != nil || !owner.currentCondition("Ready") ||
		owner.Status.LastAppliedRevision != revision || owner.Status.LastAttemptedRevision != revision {
		return deployment{}, errors.New("infrastructure is not Ready at the verified Flux revision")
	}
	agents := make(map[string]bool)
	for _, entry := range owner.Status.Inventory.Entries {
		id, namespaceMatches := strings.CutPrefix(entry.ID, "agentic-engineer_")
		name, kindMatches := strings.CutSuffix(id, "_api.kagent.dev_Agent")
		if !namespaceMatches || !kindMatches {
			continue
		}
		if !namePattern.MatchString(name) || entry.Version != "v1alpha3" || agents[name] {
			return deployment{}, errors.New("infrastructure Agent inventory has an ambiguous identity")
		}
		agents[name] = true
	}
	if len(agents) == 0 {
		return deployment{}, errors.New("infrastructure Agent inventory is empty")
	}
	return deployment{revision: revision, agents: agents}, nil
}

func observe(ctx context.Context, read readFunc) (snapshot, error) {
	var result snapshot
	before, err := verifiedDeployment(ctx, read)
	if err != nil {
		return result, err
	}
	raw, err := read(ctx, agentsPath)
	var list struct {
		Kind       string `json:"kind"`
		APIVersion string `json:"apiVersion"`
		Metadata   struct {
			Continue string `json:"continue"`
		} `json:"metadata"`
		Items []resource `json:"items"`
	}
	if err != nil || json.Unmarshal(raw, &list) != nil || list.Kind != "AgentList" ||
		list.APIVersion != "api.kagent.dev/v1alpha3" || list.Metadata.Continue != "" || len(list.Items) != len(before.agents) {
		return result, errors.New("the Agent inventory is absent or incomplete")
	}
	bindings := make([]agentBinding, 0, len(list.Items))
	names, ids := make(map[string]bool), make(map[string]bool)
	for _, agent := range list.Items {
		meta := agent.Metadata
		revision := agent.Status.LatestSuccessfulRevision
		if meta.Namespace != "agentic-engineer" || !before.agents[meta.Name] || !uidPattern.MatchString(meta.UID) ||
			meta.UID == "00000000-0000-0000-0000-000000000000" || names[meta.Name] || ids[meta.UID] ||
			meta.Labels["kustomize.toolkit.fluxcd.io/name"] != "infrastructure" ||
			meta.Labels["kustomize.toolkit.fluxcd.io/namespace"] != "flux-system" || !agent.currentCondition("Ready") ||
			!revisionPattern.MatchString(revision) || agent.Status.DesiredRevision != revision {
			return result, errors.New("the Agent identity is not unique, Flux-owned, and Ready at its desired revision")
		}
		names[meta.Name], ids[meta.UID] = true, true
		bindings = append(bindings, agentBinding{Namespace: meta.Namespace, Agent: meta.Name, UID: meta.UID, Revision: revision})
	}
	after, err := verifiedDeployment(ctx, read)
	if err != nil || before.revision != after.revision || !maps.Equal(before.agents, after.agents) {
		return result, errors.New("the Flux revision or Agent inventory changed during readback")
	}
	sort.Slice(bindings, func(i, j int) bool { return bindings[i].Agent < bindings[j].Agent })
	return snapshot{Revision: before.revision, Agents: bindings}, nil
}

type boundedOutput struct{ buffer bytes.Buffer }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if b.buffer.Len()+len(p) > 2<<20 {
		return 0, errors.New("the Kubernetes readback exceeds the observation limit")
	}
	return b.buffer.Write(p)
}

func kubectlRead(ctx context.Context, path string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "kubectl", "--context=admin@prod", "--request-timeout=15s", "get", "--raw", path)
	var output boundedOutput
	cmd.Stdout, cmd.Stderr = &output, io.Discard
	if err := cmd.Run(); err != nil {
		return nil, errors.New("the Kubernetes readback failed")
	}
	return output.buffer.Bytes(), nil
}

func allowedEnvironment(get func(string) string) bool {
	return get("GITHUB_REPOSITORY") == "devantler-tech/platform" && get("GITHUB_EVENT_NAME") == "workflow_dispatch" &&
		get("GITHUB_REF") == "refs/heads/main" && get("GITHUB_RUN_ATTEMPT") == "1" &&
		get("PROD_OPERATION") == "observe-kagent-identities" && commitPattern.MatchString(get("GITHUB_SHA"))
}

func main() {
	if len(os.Args) != 1 || !allowedEnvironment(os.Getenv) {
		fmt.Fprintln(os.Stderr, "KAGENT_AGENT_IDENTITIES=UNVERIFIED")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	result, err := observe(ctx, kubectlRead)
	if err != nil {
		fmt.Fprintf(os.Stderr, "KAGENT_AGENT_IDENTITIES=UNVERIFIED: %v\n", err)
		os.Exit(2)
	}
	result.SourceSHA = os.Getenv("GITHUB_SHA")
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		os.Exit(2)
	}
}
