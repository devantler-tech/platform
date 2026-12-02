package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestOpenBaoNewSourceOnlyFinalizesAlreadyReboundPair(t *testing.T) {
	record := openBaoPairRecord{Plan: openBaoPairPlanFixture(t), Phase: openBaoPairResuming}
	newSource := strings.Repeat("b", 40)
	for _, tt := range []struct {
		name        string
		phase       openBaoPairPhase
		compareBase string
		relation    string
		want        bool
	}{
		{"reviewed descendant finalizes", openBaoPairResuming, record.Plan.Source, "ahead", true},
		{"earlier journal cannot authorize changed source", openBaoPairRebound, record.Plan.Source, "ahead", false},
		{"diverged history cannot authorize changed source", openBaoPairResuming, record.Plan.Source, "diverged", false},
		{"another ancestor cannot authorize changed source", openBaoPairResuming, newSource, "ahead", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := record
			r.Phase = tt.phase
			calls := 0
			run := func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
				calls++
				want := "repos/devantler-tech/platform/compare/" + r.Plan.Source + "..." + newSource
				if program != "gh" || len(args) != 2 || args[0] != "api" || args[1] != want {
					return nil, fmt.Errorf("unexpected ancestry request: %s %v", program, args)
				}
				return json.Marshal(object{"status": tt.relation, "ahead_by": 2, "behind_by": 0,
					"base_commit":       object{"sha": r.Plan.Source, "commit": object{"verification": object{"verified": true}}},
					"merge_base_commit": object{"sha": tt.compareBase}})
			}
			err := verifyOpenBaoResumeSource(t.Context(), run, r, newSource)
			if (err == nil) != tt.want || (tt.phase != openBaoPairResuming && calls != 0) {
				t.Fatalf("source accepted=%v calls=%d, want %v", err == nil, calls, tt.want)
			}
		})
	}
}
