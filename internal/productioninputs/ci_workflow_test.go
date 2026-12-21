package productioninputs

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestOnlyPRManifestRegressionsChanged(t *testing.T) {
	contents, err := os.ReadFile("../../" + CIWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	base := string(contents)
	marker := "  " + manifestRegressionJob + ":\n"
	prefix, job, found := strings.Cut(base, marker)
	if !found || !strings.Contains(job, "      max-parallel: 3\n") {
		t.Fatal("the fixture needs the real pull-request regression matrix")
	}
	changed := prefix + marker + strings.Replace(job, "      max-parallel: 3\n", "      max-parallel: 2\n", 1)
	mutateJob := func(from, to string) string {
		if !strings.Contains(job, from) {
			t.Fatalf("the fixture does not contain %q", from)
		}
		return prefix + marker + strings.Replace(job, from, to, 1)
	}
	const regular = "100644 blob abcd\t" + CIWorkflow + "\x00"
	for _, test := range []struct {
		name, after, entry string
		want               bool
	}{
		{"matrix scheduling changes", changed, regular, true},
		{"a test command changes", mutateJob("bash scripts/tests/test-ksail-operator-startup-order.sh", "bash scripts/tests/test-ksail-operator-startup-order.sh --refresh"), regular, true},
		{"merge groups may run the job", mutateJob("github.event_name == 'pull_request'", "github.event_name == 'merge_group'"), regular, false},
		{"a job header changes", mutateJob("    runs-on: ubuntu-latest", "    runs-on: ubuntu-24.04-arm"), regular, false},
		{"another job changes too", strings.Replace(changed, "  deploy-prod:\n", "  deploy-prod:\n    timeout-minutes: 30\n", 1), regular, false},
		{"an anchored step could be reused", mutateJob("    steps:\n", "    steps: &shared\n"), regular, false},
		{"a second document changes the inputs", changed + "\n---\njobs: {}\n", regular, false},
		{"a duplicate job key changes the inputs", changed + "  validate-manifest-regressions: {}\n", regular, false},
		{"source lines use carriage returns", strings.ReplaceAll(changed, "\n", "\r"), regular, false},
		{"source lines mix separators", strings.Replace(changed, marker, strings.ReplaceAll(marker, "\n", "\r"), 1), regular, false},
		{"workflow mode changed", changed, "100755 blob abcd\t" + CIWorkflow + "\x00", false},
		{"workflow is missing", changed, "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			readGit := func(args ...string) ([]byte, error) {
				switch {
				case args[0] == "ls-tree" && args[2] == "base":
					return []byte(regular), nil
				case args[0] == "ls-tree" && args[2] == "head":
					return []byte(test.entry), nil
				case args[0] == "show" && args[1] == "base:"+CIWorkflow:
					return contents, nil
				case args[0] == "show" && args[1] == "head:"+CIWorkflow:
					return []byte(test.after), nil
				default:
					return nil, errors.New("unexpected git invocation")
				}
			}
			if got := OnlyPRManifestRegressionsChanged("base", "head", readGit); got != test.want {
				t.Fatalf("only PR regression changes = %t, want %t", got, test.want)
			}
		})
	}
}
