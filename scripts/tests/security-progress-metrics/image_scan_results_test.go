package securityprogress_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/yaml"
)

// The daily check must fail on a missing or old image result and on anything it could
// not check, and must ignore gaps on the other surfaces.
func TestImageScanResultsCheck(t *testing.T) {
	raw, err := os.ReadFile("../../../k8s/bases/infrastructure/coroot/components/security-progress/cron-job-image-scan-results.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var job batchv1.CronJob
	if err := yaml.UnmarshalStrict(raw, &job); err != nil {
		t.Fatal(err)
	}
	if job.Annotations["kustomize.toolkit.fluxcd.io/substitute"] != "disabled" {
		t.Fatal("Flux substitution would blank the script's variables")
	}
	if job.Spec.FailedJobsHistoryLimit == nil || *job.Spec.FailedJobsHistoryLimit < 2 {
		t.Fatal("cronjob-failure-alert needs two retained failures")
	}
	if job.Spec.Suspend == nil || !*job.Spec.Suspend {
		t.Fatal("verify current production coverage before activation")
	}
	command := job.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Command
	if len(command) != 3 {
		t.Fatalf("unexpected command: %v", command)
	}
	const complete = "COVERAGE vulnerability expected=3 current=3 missing=0 stale=0 split=0\n"
	for name, tt := range map[string]struct {
		report string
		rc     string
		exit   int
		state  string
	}{
		"complete":            {complete, "0", 0, "CURRENT"},
		"gap elsewhere":       {"MISSING posture a\nSTALE runtime b\n" + complete, "1", 0, "CURRENT"},
		"image without":       {"MISSING vulnerability i sha256:1\n" + complete, "1", 1, "INCOMPLETE"},
		"image with old":      {"STALE vulnerability i sha256:1 scanned x\n" + complete, "1", 1, "INCOMPLETE"},
		"result changed":      {"SPLIT vulnerability scans/report listed=9 stored=8\n" + complete, "1", 2, "UNKNOWN"},
		"check failed":        {complete, "2", 2, "UNKNOWN"},
		"works on a retry":    {complete, "retry", 0, "CURRENT"},
		"empty report":        {"", "0", 2, "UNKNOWN"},
		"no image was wanted": {"COVERAGE vulnerability expected=0 current=0 missing=0 stale=0 split=0\n", "0", 2, "UNKNOWN"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, content := range map[string]string{
				"report":                             tt.report,
				"check-kubescape-result-coverage.sh": checker(dir, tt.rc),
				"kubescape-unscanned-namespaces.tsv": "",
			} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Mkdir(filepath.Join(dir, "tmp"), 0o700); err != nil {
				t.Fatal(err)
			}
			script := strings.NewReplacer("/config/", dir+"/", "/tmp/", dir+"/tmp/", "sleep 30", "true").Replace(command[2])
			cmd := exec.CommandContext(t.Context(), "bash", command[1], script)
			out, _ := cmd.CombinedOutput()
			if got := cmd.ProcessState.ExitCode(); got != tt.exit || !strings.Contains(string(out), "IMAGE_SCAN_RESULTS="+tt.state) {
				t.Errorf("exit %d, output %q; want exit %d and state %s", got, out, tt.exit, tt.state)
			}
		})
	}
}

// checker stands in for the coverage check. "retry" fails the first time only.
func checker(dir, rc string) string {
	if rc == "retry" {
		return "[ -e " + dir + "/tried ] || { touch " + dir + "/tried; exit 2; }\ncat " + dir + "/report\n"
	}
	return "cat " + dir + "/report\nexit " + rc + "\n"
}
