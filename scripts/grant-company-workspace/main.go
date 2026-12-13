package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

const namespace = "business-site"
const grantJobName = "business-site-company-grant"

//go:embed job.yaml
var jobTemplate string

type release struct {
	revision string
	image    string
}

type kubectl func(context.Context, string, ...string) ([]byte, error)

type metadata struct {
	Generation        int64
	DeletionTimestamp *time.Time
}

type condition struct {
	Type, Status       string
	ObservedGeneration int64
}

func currentCondition(conditions []condition, name string, generation int64) bool {
	return slices.ContainsFunc(conditions, func(c condition) bool {
		return c.Type == name && c.Status == "True" && c.ObservedGeneration == generation
	})
}

type fluxStatus struct {
	ObservedGeneration  int64
	Conditions          []condition
	LastAppliedRevision string
	Artifact            struct{ Revision string }
}

func (s fluxStatus) ready(m metadata, condition string) bool {
	return m.DeletionTimestamp == nil && m.Generation > 0 && s.ObservedGeneration == m.Generation &&
		currentCondition(s.Conditions, "Ready", m.Generation) &&
		currentCondition(s.Conditions, condition, m.Generation)
}

func verifyRelease(ctx context.Context, run kubectl, expected release) error {
	var source struct {
		Metadata metadata
		Spec     struct {
			URL    string
			Verify struct{ Provider string }
		}
		Status fluxStatus
	}
	if err := get(ctx, run, &source, "ocirepository", namespace); err != nil {
		return err
	}
	if !source.Status.ready(source.Metadata, "SourceVerified") ||
		source.Spec.URL != "oci://ghcr.io/devantler-tech/business-site/manifests" ||
		source.Spec.Verify.Provider != "cosign" || source.Status.Artifact.Revision != expected.revision {
		return errors.New("expected signed portal source is not Ready")
	}

	var kustomization struct {
		Metadata metadata
		Spec     struct {
			SourceRef struct{ Kind, Name, Namespace string }
		}
		Status fluxStatus
	}
	if err := get(ctx, run, &kustomization, "kustomization", namespace); err != nil {
		return err
	}
	ref := kustomization.Spec.SourceRef
	if !kustomization.Status.ready(kustomization.Metadata, "Healthy") ||
		ref.Kind != "OCIRepository" || ref.Name != namespace || (ref.Namespace != "" && ref.Namespace != namespace) ||
		kustomization.Status.LastAppliedRevision != expected.revision {
		return errors.New("expected portal reconciliation is not healthy")
	}

	var deployment struct {
		Metadata metadata
		Spec     struct {
			Replicas int
			Template struct {
				Spec struct {
					Containers []struct{ Name, Image string }
				}
			}
		}
		Status struct {
			ObservedGeneration                                          int64
			Replicas, UpdatedReplicas, ReadyReplicas, AvailableReplicas int
		}
	}
	if err := get(ctx, run, &deployment, "deployment", namespace); err != nil {
		return err
	}
	desired, status := deployment.Spec.Replicas, deployment.Status
	containers := deployment.Spec.Template.Spec.Containers
	if deployment.Metadata.DeletionTimestamp != nil || deployment.Metadata.Generation < 1 ||
		status.ObservedGeneration != deployment.Metadata.Generation ||
		desired < 1 || status.Replicas != desired || status.UpdatedReplicas != desired ||
		status.ReadyReplicas != desired || status.AvailableReplicas != desired ||
		len(containers) != 1 || containers[0].Name != namespace || containers[0].Image != expected.image {
		return errors.New("expected portal image is not serving with all replicas Ready")
	}
	return nil
}

func get(ctx context.Context, run kubectl, dest any, resource, name string) error {
	body, err := run(ctx, "", "get", resource, name, "-o", "json")
	if err != nil {
		return fmt.Errorf("read %s: %w", resource, err)
	}
	if err := json.Unmarshal(body, dest); err != nil {
		return fmt.Errorf("decode %s: %w", resource, err)
	}
	return nil
}

type job struct {
	Metadata struct {
		UID               string
		DeletionTimestamp *time.Time
	}
	Status struct {
		Conditions []condition
		Succeeded  int
		Failed     int
	}
}

var (
	runIDPattern  = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	sourcePattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+@sha256:[0-9a-f]{64}$`)
	imagePattern  = regexp.MustCompile(`^ghcr\.io/devantler-tech/business-site@sha256:[0-9a-f]{64}$`)
)

func grantJobImage() (string, error) {
	var manifest struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct{ Name, Image string }
				}
			}
		}
	}
	if err := yaml.Unmarshal([]byte(jobTemplate), &manifest); err != nil {
		return "", fmt.Errorf("decode company grant Job: %w", err)
	}
	containers := manifest.Spec.Template.Spec.Containers
	if len(containers) != 1 || containers[0].Name != "grant" || !imagePattern.MatchString(containers[0].Image) {
		return "", errors.New("company grant Job requires one pinned application image")
	}
	return containers[0].Image, nil
}

func grant(ctx context.Context, run kubectl, revision, runID string) error {
	if !runIDPattern.MatchString(runID) || !sourcePattern.MatchString(revision) {
		return errors.New("invalid company grant run or release pin")
	}
	image, err := grantJobImage()
	if err != nil {
		return err
	}
	if err := verifyRelease(ctx, run, release{revision: revision, image: image}); err != nil {
		return err
	}

	name := grantJobName + "-" + runID
	manifest := strings.Replace(jobTemplate, "name: "+grantJobName+"\n", "name: "+name+"\n", 1)
	if manifest == jobTemplate {
		return errors.New("company grant Job name could not be bound to the workflow run")
	}
	raw, err := run(ctx, manifest, "create", "-f", "-", "-o", "json")
	if err != nil {
		return fmt.Errorf("create company grant Job: %w", err)
	}
	var created job
	if json.Unmarshal(raw, &created) != nil || created.Metadata.UID == "" {
		return errors.New("company grant Job UID was not returned")
	}
	return waitForGrant(ctx, run, name, created.Metadata.UID)
}

func waitForGrant(ctx context.Context, run kubectl, name, uid string) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		var live job
		if err := get(ctx, run, &live, "job", name); err != nil {
			return err
		}
		if live.Metadata.UID != uid || live.Metadata.DeletionTimestamp != nil {
			return errors.New("company grant Job changed while waiting for completion")
		}
		if live.Status.Failed > 0 {
			return errors.New("company grant Job failed")
		}
		if live.hasCondition("Failed") {
			return errors.New("company grant Job failed")
		}
		if live.Status.Succeeded == 1 && live.hasCondition("Complete") {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (j job) hasCondition(name string) bool {
	return slices.ContainsFunc(j.Status.Conditions, func(c condition) bool {
		return c.Type == name && c.Status == "True"
	})
}

func runKubectl(ctx context.Context, manifest string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--context=admin@prod", "--namespace=" + namespace, "--request-timeout=20s"}, args...)...)
	cmd.Stdin = strings.NewReader(manifest)
	return cmd.Output()
}

func main() {
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("PROD_OPERATION") != "grant-company-workspace" ||
		os.Getenv("GITHUB_REPOSITORY") != "devantler-tech/platform" || os.Getenv("GITHUB_REF") != "refs/heads/main" ||
		os.Getenv("GITHUB_RUN_ATTEMPT") != "1" || os.Getenv("GITHUB_ACTOR") != "devantler" ||
		os.Getenv("GITHUB_WORKFLOW_REF") != "devantler-tech/platform/.github/workflows/grant-company-workspace.yaml@refs/heads/main" {
		fmt.Fprintln(os.Stderr, "company grant requires the protected production workflow")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	if err := grant(ctx, runKubectl, reviewedRevision, os.Getenv("GITHUB_RUN_ID")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Println("Company workspace grant recorded.")
}
