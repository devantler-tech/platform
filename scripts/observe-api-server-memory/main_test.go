package main

import (
	"strings"
	"testing"
)

func TestAllowedEnvironmentRequiresFixedProtectedDispatch(t *testing.T) {
	values := map[string]string{
		"GITHUB_REPOSITORY":  "devantler-tech/platform",
		"GITHUB_EVENT_NAME":  "workflow_dispatch",
		"GITHUB_REF":         "refs/heads/main",
		"GITHUB_RUN_ATTEMPT": "1",
		"GITHUB_SHA":         strings.Repeat("a", 40),
		"PROD_OPERATION":     "observe-api-server-memory",
	}
	read := func(key string) string { return values[key] }
	if !allowedEnvironment(read) {
		t.Fatal("the protected dispatch was rejected")
	}
	for key, original := range values {
		values[key] = "wrong"
		if allowedEnvironment(read) {
			t.Errorf("%s was not enforced", key)
		}
		values[key] = original
	}
}
