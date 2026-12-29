package kturbineplace

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The daily look compares every model with the ones in use, so its rules have to name what the agents really run on.
func TestTheMarketRulesNameTheModelsInUse(t *testing.T) {
	var rules struct {
		InUse []struct{ Provider, Model string }
	}
	if err := json.Unmarshal([]byte(text(runObjects(t)["ConfigMap/kturbine/kturbine-market"], "data", "rules.json")), &rules); err != nil {
		t.Fatal(err)
	}
	var named, used []string
	for _, id := range rules.InUse {
		named = append(named, id.Provider+"/"+id.Model)
	}
	for _, doc := range production(t) {
		if doc["kind"] == "ModelConfig" {
			used = append(used, strings.ToLower(text(doc, "spec", "provider"))+"/"+text(doc, "spec", "model"))
		}
	}
	slices.Sort(named)
	slices.Sort(used)
	if used = slices.Compact(used); len(used) == 0 || !slices.Equal(named, used) {
		t.Errorf("the rules name %v, but the agents run on %v", named, used)
	}
}

// The log gets a short report, and a day without a good list still ends as a failure.
func TestTheMarketReportIsShortAndKeepsTheFailure(t *testing.T) {
	job := runObjects(t)["CronJob/kturbine/kturbine-market"]
	container := list(job, "spec", "jobTemplate", "spec", "template", "spec", "containers")[0]
	var command []string
	for _, part := range list(container, "command") {
		command = append(command, part.(string))
	}
	const full = `{"readOn":"2027-01-02T04:10:00Z","models":3,"problem":"P","warnings":["W"],"test":[{"model":"T"}],
		"recommend":[{"model":"R"}],"rejected":[{"model":"X"},{"model":"Y"}],
		"changes":[{"provider":"p","model":"m","changes":["new","prices"],"after":{"model":"m"}}]}`
	want := parse(t, `{"readOn":"2027-01-02T04:10:00Z","models":3,"problem":"P","warnings":["W"],"test":[{"model":"T"}],
		"recommend":[{"model":"R"}],"recommended":1,"rejected":2,"changes":["p/m: new, prices"]}`)
	for code, fails := range map[string]bool{"0": false, "1": true} {
		dir := t.TempDir()
		stand := "#!/bin/sh\ncat <<'END'\n" + full + "\nEND\nexit " + code + "\n"
		if err := os.WriteFile(filepath.Join(dir, "kturbine"), []byte(stand), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(command[0], command[1:]...)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		out, err := cmd.Output()
		if (err != nil) != fails {
			t.Errorf("the command ended with %v for a run that ended with %s", err, code)
		}
		if got := parse(t, string(out)); !reflect.DeepEqual(got, want) {
			t.Errorf("the report is %v", got)
		}
	}
}
