// observe-legacy-kubelet-consumers checks two production read surfaces that
// the ordinary Platform reader cannot access.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
	"sigs.k8s.io/yaml"
)

const (
	serviceName     = "kube-prometheus-stack-kubelet"
	servicePath     = "/api/v1/namespaces/kube-system/services/" + serviceName
	templatePath    = "/api/v1/podtemplates?limit=500"
	prometheusProxy = "/api/v1/namespaces/observability/services/coroot-prometheus:9090/proxy/api/v1"
	targetsPath     = prometheusProxy + "/targets?state=active"
	configPath      = prometheusProxy + "/status/config"
	maxResponse     = 16 << 20
)

type getFunc func(context.Context, string) ([]byte, error)

type report struct {
	StoredTemplates        int  `json:"storedTemplates"`
	MatchingTemplates      int  `json:"matchingTemplates"`
	ActiveScrapes          int  `json:"activeScrapes"`
	MatchingScrapes        int  `json:"matchingScrapes"`
	MetricsConfigReference bool `json:"metricsConfigReference"`
}

type identity struct {
	Name, Namespace, UID, ResourceVersion string
}

type evidence struct {
	result         report
	service        identity
	templateDigest [32]byte
	configDigest   [32]byte
}

func readJSON(ctx context.Context, get getFunc, path string, into any) error {
	body, err := get(ctx, path)
	if err != nil || len(body) == 0 || len(body) > maxResponse ||
		strictjson.Validate(body, nil) != nil || json.Unmarshal(body, into) != nil {
		return errors.New("incomplete or unreadable response")
	}
	return nil
}

func readService(ctx context.Context, get getFunc) (identity, error) {
	var service struct {
		APIVersion, Kind string
		Metadata         struct {
			identity
			Labels            map[string]string
			DeletionTimestamp *time.Time
		}
		Spec struct {
			Type, ClusterIP, ExternalName string
			ExternalIPs                   []string
			Selector                      map[string]string
		}
	}
	err := readJSON(ctx, get, servicePath, &service)
	meta, spec := service.Metadata, service.Spec
	if err != nil || service.APIVersion != "v1" || service.Kind != "Service" ||
		meta.Name != serviceName || meta.Namespace != "kube-system" || meta.UID == "" || meta.ResourceVersion == "" ||
		meta.DeletionTimestamp != nil || meta.Labels["app.kubernetes.io/managed-by"] != "prometheus-operator" ||
		meta.Labels["app.kubernetes.io/name"] != "kubelet" || spec.Type != "ClusterIP" || spec.ClusterIP != "None" ||
		spec.ExternalName != "" || len(spec.ExternalIPs) != 0 || len(spec.Selector) != 0 {
		return identity{}, errors.New("former monitoring Service identity or shape could not be verified")
	}
	return meta.identity, nil
}

func readTemplates(ctx context.Context, get getFunc, result *report) ([32]byte, error) {
	var list struct {
		APIVersion, Kind string
		Metadata         struct{ ResourceVersion, Continue string }
		Items            []struct {
			Metadata identity
			Template json.RawMessage
		}
	}
	err := readJSON(ctx, get, templatePath, &list)
	if err != nil || list.APIVersion != "v1" || list.Kind != "PodTemplateList" ||
		list.Items == nil || list.Metadata.Continue != "" || list.Metadata.ResourceVersion == "" {
		return [32]byte{}, errors.New("stored Pod template inventory is incomplete")
	}
	seen := make(map[string]bool, len(list.Items))
	rows := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		meta := item.Metadata
		template := bytes.TrimSpace(item.Template)
		if meta.UID == "" || meta.ResourceVersion == "" || meta.Namespace == "" || meta.Name == "" ||
			seen[meta.UID] || len(template) == 0 || template[0] != '{' {
			return [32]byte{}, errors.New("stored Pod template identity or content is incomplete")
		}
		seen[meta.UID] = true
		row, err := json.Marshal(item)
		if err != nil {
			return [32]byte{}, errors.New("stored Pod template evidence could not be encoded")
		}
		rows = append(rows, string(row))
		if referencesService(template) {
			result.MatchingTemplates++
		}
	}
	result.StoredTemplates = len(list.Items)
	slices.Sort(rows)
	return sha256.Sum256([]byte(strings.Join(rows, "\n"))), nil
}

func readTargets(ctx context.Context, get getFunc, result *report) error {
	var targets struct {
		Status string
		Data   struct {
			ActiveTargets []struct {
				DiscoveredLabels map[string]string
				Labels           map[string]string
				ScrapeURL        string
			}
		}
	}
	err := readJSON(ctx, get, targetsPath, &targets)
	if err != nil || targets.Status != "success" || targets.Data.ActiveTargets == nil {
		return errors.New("active scrape target inventory is incomplete")
	}
	for _, target := range targets.Data.ActiveTargets {
		if target.DiscoveredLabels == nil || target.Labels == nil || target.ScrapeURL == "" {
			return errors.New("active scrape target identity is incomplete")
		}
		if referencesService([]byte(target.ScrapeURL)) ||
			labelsReferenceService(target.Labels) || labelsReferenceService(target.DiscoveredLabels) {
			result.MatchingScrapes++
		}
	}
	result.ActiveScrapes = len(targets.Data.ActiveTargets)
	return nil
}

func readConfig(ctx context.Context, get getFunc, result *report) ([32]byte, error) {
	var config struct {
		Status string
		Data   struct{ YAML string }
	}
	err := readJSON(ctx, get, configPath, &config)
	if err != nil || config.Status != "success" || strings.TrimSpace(config.Data.YAML) == "" {
		return [32]byte{}, errors.New("running metrics collector configuration is unreadable")
	}
	canonical, err := yaml.YAMLToJSONStrict([]byte(config.Data.YAML))
	if err != nil || len(canonical) == 0 || canonical[0] != '{' {
		return [32]byte{}, errors.New("running metrics collector configuration is incomplete")
	}
	result.MetricsConfigReference = referencesService(canonical)
	return sha256.Sum256(canonical), nil
}

func referencesService(body []byte) bool {
	return bytes.Contains(bytes.ToLower(body), []byte(serviceName))
}

func labelsReferenceService(labels map[string]string) bool {
	for _, value := range labels {
		if referencesService([]byte(value)) {
			return true
		}
	}
	return false
}

func readEvidence(ctx context.Context, get getFunc) (evidence, error) {
	var observation evidence
	var err error
	if observation.service, err = readService(ctx, get); err != nil {
		return evidence{}, err
	}
	if observation.templateDigest, err = readTemplates(ctx, get, &observation.result); err != nil {
		return evidence{}, err
	}
	if observation.configDigest, err = readConfig(ctx, get, &observation.result); err != nil {
		return evidence{}, err
	}
	if err = readTargets(ctx, get, &observation.result); err != nil {
		return evidence{}, err
	}
	return observation, nil
}

func observe(ctx context.Context, get getFunc) (report, error) {
	first, err := readEvidence(ctx, get)
	if err != nil {
		return report{}, err
	}
	second, err := readEvidence(ctx, get)
	if err != nil {
		return report{}, err
	}
	// List resource versions can advance with unrelated cluster writes. Compare
	// the actual template records, Service identity, config and observed
	// references across both reads.
	if first != second {
		return report{}, errors.New("Service or consumer evidence changed during observation")
	}
	return second.result, nil
}

func nativeGet(ctx context.Context, path string) ([]byte, error) {
	switch path {
	case servicePath, templatePath, targetsPath, configPath:
	default:
		return nil, errors.New("path outside the fixed observation scope")
	}
	cmd := exec.CommandContext(ctx, "kubectl", "--request-timeout=16s", "get", "--raw", path)
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil, errors.New("could not start the read-only Kubernetes client")
	}
	body, readErr := io.ReadAll(io.LimitReader(stdout, maxResponse+1))
	if len(body) > maxResponse || readErr != nil {
		_ = cmd.Process.Kill()
	}
	if err := cmd.Wait(); err != nil || readErr != nil || len(body) > maxResponse {
		return nil, errors.New("fixed production read failed")
	}
	return body, nil
}

func main() {
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "this observer accepts no arguments")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	result, err := observe(ctx, nativeGet)
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(result)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
