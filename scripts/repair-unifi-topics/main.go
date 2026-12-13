// Repair retired topics retained by the provider on the existing UniFi repository.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"time"
)

const (
	workflowRef  = "devantler-tech/platform/.github/workflows/repair-unifi-topics.yaml@refs/heads/main"
	repoAPI      = "repo.github.m.upbound.io/v1alpha1"
	repoKind     = "repository.repo.github.m.upbound.io"
	namespace    = "github-config"
	repoName     = "unifi"
	topicPath    = "/spec/forProvider/topics"
	catalog      = "https://api.github.com/repos/devantler-tech/.github/contents/deploy/repositories/unifi.yaml?ref=main"
	catalogBlob  = "f94abb472a8d12c3b817df384486a8b8f1912d36"
	githubTopics = "https://api.github.com/repos/devantler-tech/unifi/topics"
)

var (
	desired = []string{"crossplane", "flux", "gitops", "iac", "platform-tenant", "ubiquiti", "unifi"}
	retired = []string{"opentofu", "terraform", "tofu-controller"}
)

type managedFields struct {
	Manager, Operation, Subresource string
	FieldsV1                        struct {
		Spec struct {
			ForProvider struct {
				Topics map[string]json.RawMessage `json:"f:topics"`
			} `json:"f:forProvider"`
		} `json:"f:spec"`
	}
}

type repository struct {
	APIVersion, Kind string
	Metadata         struct {
		UID, ResourceVersion, Namespace, Name string
		Annotations                           map[string]string
		ManagedFields                         []managedFields
	}
	Spec struct {
		ManagementPolicies []string
		ForProvider        struct {
			Name   string
			Topics []string
		}
	}
}

type operation struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := repair(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("The UniFi managed resource and GitHub both have the declared topics")
}

func repair(ctx context.Context) error {
	if os.Getenv("GITHUB_WORKFLOW_REF") != workflowRef || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("KUBECONFIG") == "" {
		return errors.New("requires the protected first-attempt UniFi repair workflow")
	}
	if err := verifyCatalog(ctx); err != nil {
		return err
	}
	current, err := readRepository(ctx)
	if err != nil {
		return err
	}
	patch, err := planRepair(current)
	if err != nil {
		return err
	}
	if len(patch) != 0 {
		payload, err := json.Marshal(patch)
		if err != nil {
			return errors.New("could not encode the topic correction")
		}
		args := []string{"patch", repoKind, repoName, "--type=json", "--patch", string(payload), "--output=json"}
		if _, err := kubectl(ctx, append(slices.Clone(args), "--dry-run=server")...); err != nil {
			return errors.New("topic correction refused by production admission")
		}
		if err := verifyCatalog(ctx); err != nil {
			return err
		}
		if _, err := kubectl(ctx, args...); err != nil {
			return errors.New("managed resource changed before the topic correction could apply")
		}
	}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		observed, err := readRepository(ctx)
		if err != nil {
			return fmt.Errorf("verify the managed UniFi repository: %w", err)
		}
		if observed.Metadata.UID != current.Metadata.UID || !sameSet(observed.Spec.ForProvider.Topics, desired) {
			return errors.New("the declaration did not remain applied to the managed resource")
		}
		var public struct{ Names []string }
		if githubRead(ctx, githubTopics, &public) == nil && sameSet(public.Names, desired) {
			return verifyCatalog(ctx)
		}
		select {
		case <-ctx.Done():
			return errors.New("GitHub did not converge while the operation was active")
		case <-ticker.C:
		}
	}
}

func verifyCatalog(ctx context.Context) error {
	var file struct{ SHA, Type, Path string }
	if githubRead(ctx, catalog, &file) != nil || file.SHA != catalogBlob ||
		file.Type != "file" || file.Path != "deploy/repositories/unifi.yaml" {
		return errors.New("the reviewed UniFi catalog declaration changed")
	}
	return nil
}

func readRepository(ctx context.Context) (repository, error) {
	var current repository
	value, err := kubectl(ctx, "get", repoKind, repoName, "--show-managed-fields", "--output=json")
	if err != nil || json.Unmarshal(value, &current) != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return repository{}, contextErr
		}
		return repository{}, errors.New("the managed UniFi repository could not be read")
	}
	return current, nil
}

func planRepair(current repository) ([]operation, error) {
	meta := current.Metadata
	if current.APIVersion != repoAPI || current.Kind != "Repository" || meta.Namespace != namespace ||
		meta.Name != repoName || meta.Annotations["crossplane.io/external-name"] != repoName ||
		current.Spec.ForProvider.Name != repoName || meta.UID == "" || meta.ResourceVersion == "" ||
		!sameSet(current.Spec.ManagementPolicies, []string{"Observe", "Create", "Update"}) {
		return nil, errors.New("the repository does not match the reviewed identity and management policy")
	}
	topics := current.Spec.ForProvider.Topics
	if sameSet(topics, desired) {
		return nil, nil
	}
	if !sameSet(topics, append(slices.Clone(desired), retired...)) || !ownersMatch(meta.ManagedFields) {
		return nil, errors.New("unexpected topics or ownership, so no change was made")
	}
	return []operation{
		{"test", "/metadata/uid", meta.UID},
		{"test", "/metadata/resourceVersion", meta.ResourceVersion},
		{"test", topicPath, topics},
		{"replace", topicPath, desired},
	}, nil
}

func ownersMatch(managers []managedFields) bool {
	flux, provider := map[string]bool{}, map[string]bool{}
	for _, owner := range managers {
		if owner.Subresource != "" {
			continue
		}
		fields := owner.FieldsV1.Spec.ForProvider.Topics
		if owner.Manager == "kustomize-controller" && owner.Operation == "Apply" {
			for key := range fields {
				flux[key] = true
			}
		}
		for _, topic := range retired {
			key := "v:" + strconv.Quote(topic)
			if _, found := fields[key]; !found {
				continue
			}
			if owner.Manager != "provider" || owner.Operation != "Update" {
				return false
			}
			provider[key] = true
		}
	}
	for _, topic := range desired {
		if !flux["v:"+strconv.Quote(topic)] {
			return false
		}
	}
	return len(provider) == len(retired)
}

func sameSet(values, expected []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(values)), slices.Sorted(slices.Values(expected)))
}

func kubectl(ctx context.Context, args ...string) ([]byte, error) {
	fixed := []string{"--context", "admin@prod", "--namespace", namespace, "--request-timeout", "15s"}
	return exec.CommandContext(ctx, "kubectl", append(fixed, args...)...).Output()
}

func githubRead(ctx context.Context, target string, output any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Cache-Control", "no-cache")
	client := &http.Client{
		Timeout:       12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return errors.New("GitHub rejected the readback")
	}
	return json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(output)
}
