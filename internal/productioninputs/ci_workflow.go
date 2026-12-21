package productioninputs

import (
	"bytes"
	"io"
	"reflect"

	"gopkg.in/yaml.v3"
)

// CIWorkflow is the repository-relative path of the Platform CI workflow.
const CIWorkflow = ".github/workflows/ci.yaml"

const manifestRegressionJob = "validate-manifest-regressions"

// OnlyPRManifestRegressionsChanged proves that a CI workflow edit changed only
// the steps or strategy of the existing pull-request-only manifest job.
// All other workflow bytes, including those for deployment, must match.
func OnlyPRManifestRegressionsChanged(base, head string, readGit func(...string) ([]byte, error)) bool {
	before, ok := readManifestRegressionWorkflow(base, readGit)
	if !ok {
		return false
	}
	after, ok := readManifestRegressionWorkflow(head, readGit)
	return ok && bytes.Equal(before.prefix, after.prefix) && bytes.Equal(before.suffix, after.suffix) &&
		reflect.DeepEqual(before.jobHeader, after.jobHeader)
}

type manifestRegressionWorkflow struct {
	prefix, suffix []byte
	jobHeader      map[string]any
}

func readManifestRegressionWorkflow(commit string, readGit func(...string) ([]byte, error)) (manifestRegressionWorkflow, bool) {
	entry, err := readGit("ls-tree", "-z", commit, "--", CIWorkflow)
	if err != nil || !bytes.HasPrefix(entry, []byte("100644 blob ")) || !bytes.HasSuffix(entry, []byte("\t"+CIWorkflow+"\x00")) {
		return manifestRegressionWorkflow{}, false
	}
	contents, err := readGit("show", commit+":"+CIWorkflow)
	if err != nil {
		return manifestRegressionWorkflow{}, false
	}
	return manifestRegressionSection(contents)
}

func manifestRegressionSection(contents []byte) (manifestRegressionWorkflow, bool) {
	// The parser also recognizes non-LF line breaks. Only LF lets its line
	// numbers locate byte slices in the original document below.
	if bytes.ContainsAny(contents, "\r\u0085\u2028\u2029") {
		return manifestRegressionWorkflow{}, false
	}

	decoder := yaml.NewDecoder(bytes.NewReader(contents))
	var document, extra yaml.Node
	if decoder.Decode(&document) != nil || decoder.Decode(&extra) != io.EOF || !hasUnsharedMappings(&document) {
		return manifestRegressionWorkflow{}, false
	}
	// Decoding the document into a map rejects duplicate mapping keys. Keep the
	// syntax tree as well to locate the exact source lines of the job.
	var workflow map[string]any
	if document.Decode(&workflow) != nil || len(document.Content) != 1 {
		return manifestRegressionWorkflow{}, false
	}
	jobs, ok := workflow["jobs"].(map[string]any)
	if !ok {
		return manifestRegressionWorkflow{}, false
	}
	job, ok := jobs[manifestRegressionJob].(map[string]any)
	if !ok || job["if"] != "github.event_name == 'pull_request' && needs.changes.outputs.k8s == 'true'" || !reflect.DeepEqual(job["permissions"], map[string]any{"contents": "read"}) {
		return manifestRegressionWorkflow{}, false
	}
	steps, haveSteps := job["steps"].([]any)
	strategy, haveStrategy := job["strategy"].(map[string]any)
	if !haveSteps || len(steps) == 0 || !haveStrategy || len(strategy) == 0 {
		return manifestRegressionWorkflow{}, false
	}
	delete(job, "steps")
	delete(job, "strategy")

	root := document.Content[0]
	for index := 0; index+1 < len(root.Content); index += 2 {
		if root.Content[index].Value != "jobs" {
			continue
		}
		jobs := root.Content[index+1].Content
		for i := 0; i+2 < len(jobs); i += 2 {
			start, end := jobs[i], jobs[i+2]
			if start.Value != manifestRegressionJob || start.Column != 3 || end.Column != 3 || start.Line >= end.Line {
				continue
			}
			lines := bytes.SplitAfter(contents, []byte{'\n'})
			if start.Line < 1 || end.Line > len(lines) {
				return manifestRegressionWorkflow{}, false
			}
			return manifestRegressionWorkflow{prefix: bytes.Join(lines[:start.Line-1], nil), suffix: bytes.Join(lines[end.Line-1:], nil), jobHeader: job}, true
		}
	}
	return manifestRegressionWorkflow{}, false
}

// YAML anchors can share the body of this job with another job, including jobs
// that run in production. Refuse them anywhere in either workflow version.
func hasUnsharedMappings(node *yaml.Node) bool {
	if node.Kind == yaml.AliasNode || node.Anchor != "" || node.ShortTag() == "!!merge" {
		return false
	}
	for _, child := range node.Content {
		if !hasUnsharedMappings(child) {
			return false
		}
	}
	return true
}
