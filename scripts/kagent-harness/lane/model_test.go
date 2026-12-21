package lane

import "testing"

func TestModelSettings(t *testing.T) {
	for _, test := range []struct {
		name, effort, fallback string
		refused                bool
	}{
		{name: "unset"},
		{name: "both", effort: "medium", fallback: "claude-opus-5-5"},
		{name: "effort alone", effort: "xhigh"},
		{name: "fallback alone", fallback: "claude-opus-5-5"},
		{name: "another case", effort: "Medium", refused: true},
		{name: "not an effort", effort: "medium ", refused: true},
		{name: "another provider", fallback: "gpt-6", refused: true},
		{name: "more than a name", fallback: "claude-opus-5-5\",\"x\":\"y", refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(effortVariable, test.effort)
			t.Setenv(fallbackVariable, test.fallback)
			effort, fallback, err := ModelSettings()
			if test.refused {
				if err == nil || effort != "" || fallback != "" {
					t.Fatalf("took effort %q and fallback %q: %v", effort, fallback, err)
				}
				return
			}
			if err != nil || effort != test.effort || fallback != test.fallback {
				t.Fatalf("got effort %q and fallback %q: %v", effort, fallback, err)
			}
		})
	}
}
