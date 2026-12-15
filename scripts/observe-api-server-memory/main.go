// Command observe-api-server-memory reads the fixed post-rollout window for Platform issue #6931.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/apiservermemory"
)

const (
	operation       = "observe-api-server-memory"
	prometheusProxy = "/api/v1/namespaces/observability/services/coroot-prometheus:9090/proxy"
)

var commitPattern = regexp.MustCompile("^[0-9a-f]{40}$")

func allowedEnvironment(get func(string) string) bool {
	return get("GITHUB_REPOSITORY") == "devantler-tech/platform" && get("GITHUB_EVENT_NAME") == "workflow_dispatch" &&
		get("GITHUB_REF") == "refs/heads/main" && get("GITHUB_RUN_ATTEMPT") == "1" &&
		get("PROD_OPERATION") == operation && commitPattern.MatchString(get("GITHUB_SHA"))
}

func liveRead(ctx context.Context, path string) ([]byte, error) {
	switch {
	case path == apiservermemory.ControlPlanePath:
		return apiservermemory.KubectlRead(ctx, path)
	case strings.HasPrefix(path, apiservermemory.QueryPath+"?"):
		return apiservermemory.KubectlRead(ctx, prometheusProxy+path)
	default:
		return nil, errors.New("unexpected read")
	}
}

func main() {
	if len(os.Args) != 1 || !allowedEnvironment(os.Getenv) {
		fmt.Println("API_SERVER_MEMORY=UNVERIFIED stage=dispatch")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	report, err := apiservermemory.Observe(ctx, liveRead)
	if err != nil {
		fmt.Printf("API_SERVER_MEMORY=UNVERIFIED stage=%s\n", err)
		os.Exit(2)
	}
	report.SourceSHA = os.Getenv("GITHUB_SHA")
	if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
		os.Exit(2)
	}
}
