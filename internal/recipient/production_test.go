package recipient

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadProduction(t *testing.T) {
	key, err := ReadProduction("../../.sops.yaml", ProductionResource)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, "age1pq1") || !MatchesProduction(key) {
		t.Fatal("configured public recipient does not match the reviewed identity")
	}
}

func TestReadProductionRefusesUnapprovedPolicy(t *testing.T) {
	for _, trial := range []struct {
		name   string
		config string
	}{
		{"missing rules", "creation_rules: []"},
		{"invalid path", "creation_rules:\n- path_regex: '['"},
		{"different recipient", "creation_rules:\n- path_regex: '.*'\n  age: unapproved-recipient"},
		{"missing recipient", "creation_rules:\n- path_regex: '.*'"},
		{"duplicate recipient", "creation_rules:\n- path_regex: '.*'\n  age: one\n  age: two"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), ".sops.yaml")
			if err := os.WriteFile(configPath, []byte(trial.config), 0o600); err != nil {
				t.Fatal(err)
			}
			if key, err := ReadProduction(configPath, ProductionResource); key != "" || err == nil {
				t.Fatal("unapproved configuration produced a recipient")
			}
		})
	}
}
