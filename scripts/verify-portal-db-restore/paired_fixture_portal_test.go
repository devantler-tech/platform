package main

import (
	"encoding/json"
	"strings"
	"testing"
)

const pairedPortalFixtureUsers = `{
  "run": "5678",
  "issuer": "https://accounts-restore.portal-recovery-5678.svc.cluster.local",
  "org": "342342342",
  "users": [
    {"id": "1122334455", "creation": "2026-12-02T16:50:00Z", "subject": "CgoxMTIyMzM0NDU1EhBjdXN0b21lci16aXRhZGVs"},
    {"id": "9988776655", "creation": "2026-12-02T16:50:01Z", "subject": "Cgo5OTg4Nzc2NjU1EhBjdXN0b21lci16aXRhZGVs"}
  ]
}`

func TestPairedFixturePortalPlanBindsBothSubjects(t *testing.T) {
	plan, err := planPairedFixturePortal("5678", strings.NewReader(pairedPortalFixtureUsers))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Database != "portal_restore_fixture_5678" ||
		plan.Issuer != "https://dex-restore.portal-recovery-5678.svc.cluster.local" {
		t.Fatal("the plan did not bind the exact run-owned source database and private Dex issuer")
	}
	for _, sql := range []string{plan.SeedSQL, plan.VerifySQL} {
		for _, required := range []string{"fictional-private", "fictional-shared", plan.Issuer, "CgoxMTIyMzM0NDU1EhBjdXN0b21lci16aXRhZGVs", "Cgo5OTg4Nzc2NjU1EhBjdXN0b21lci16aXRhZGVs"} {
			if !strings.Contains(sql, required) {
				t.Fatalf("the plan omitted a fixture authority: %s", required)
			}
		}
	}
}

func TestPairedFixturePortalPlanRefusesUnboundAuthority(t *testing.T) {
	for name, modify := range map[string]func(map[string]any){
		"wrong run":     func(v map[string]any) { v["run"] = "5679" },
		"foreign host":  func(v map[string]any) { v["issuer"] = "https://accounts.devantler.tech" },
		"missing proof": func(v map[string]any) { delete(v["users"].([]any)[0].(map[string]any), "creation") },
		"unknown field": func(v map[string]any) { v["database"] = "portal" },
		"invalid org":   func(v map[string]any) { v["org"] = "not-a-fixture" },
		"single user":   func(v map[string]any) { v["users"] = v["users"].([]any)[:1] },
		"mismatched subject": func(v map[string]any) {
			v["users"].([]any)[0].(map[string]any)["subject"] = v["users"].([]any)[1].(map[string]any)["subject"]
		},
		"same identity twice": func(v map[string]any) {
			v["users"].([]any)[1] = v["users"].([]any)[0]
		},
	} {
		t.Run(name, func(t *testing.T) {
			var authority map[string]any
			if err := json.Unmarshal([]byte(pairedPortalFixtureUsers), &authority); err != nil {
				t.Fatal(err)
			}
			modify(authority)
			raw, err := json.Marshal(authority)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := planPairedFixturePortal("5678", strings.NewReader(string(raw)))
			if err == nil || plan.SeedSQL != "" || plan.VerifySQL != "" {
				t.Fatal("unbound identities produced a portal fixture plan")
			}
		})
	}
}
