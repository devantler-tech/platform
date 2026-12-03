package main

import "testing"

func TestSignInCopyRequiresQuiescentConsumers(t *testing.T) {
	tests := []struct {
		name        string
		change      func(object, object, object)
		wantBlocked bool
	}{
		{name: "terminal job and pod"},
		{name: "CronJob resumed", change: func(cron, _, _ object) {
			valueObject(cron, "spec")["suspend"] = false
		}, wantBlocked: true},
		{name: "missing terminal job signal", change: func(_, job, _ object) {
			delete(valueObject(job, "status"), "conditions")
		}, wantBlocked: true},
		{name: "job deleting", change: func(_, job, _ object) {
			valueObject(job, "metadata")["deletionTimestamp"] = "2026-12-03T02:00:00Z"
		}, wantBlocked: true},
		{name: "running mount", change: func(_, _, pod object) {
			valueObject(pod, "status")["phase"] = "Running"
		}, wantBlocked: true},
		{name: "pending destination mount", change: func(_, _, pod object) {
			valueObject(pod, "status")["phase"] = "Pending"
			valueObject(pod, "spec")["volumes"] = signInMountFixture("sign-in-v2")
		}, wantBlocked: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cron := object{
				"apiVersion": "batch/v1", "kind": "CronJob",
				"metadata": object{"name": "codex-engineer", "namespace": "codex-engineer",
					"uid": "11111111-1111-4111-8111-111111111111", "resourceVersion": "2511"},
				"spec": object{"suspend": true, "jobTemplate": object{"spec": object{
					"template": object{"spec": object{"volumes": signInMountFixture("sign-in")}},
				}}},
			}
			job := object{
				"apiVersion": "batch/v1", "kind": "Job",
				"metadata": object{"name": "old-sign-in-job", "namespace": "codex-engineer",
					"uid": "22222222-2222-4222-8222-222222222222", "resourceVersion": "2512"},
				"spec": object{"template": object{
					"spec": object{"volumes": signInMountFixture("sign-in")},
				}},
				"status": object{"conditions": []any{object{"type": "Complete", "status": "True"}}},
			}
			pod := object{
				"apiVersion": "v1", "kind": "Pod",
				"metadata": object{"name": "old-sign-in-job-pod", "namespace": "codex-engineer",
					"uid": "33333333-3333-4333-8333-333333333333", "resourceVersion": "2513"},
				"spec":   object{"volumes": signInMountFixture("sign-in")},
				"status": object{"phase": "Succeeded"},
			}
			if test.change != nil {
				test.change(cron, job, pod)
			}
			if err := verifySignInCopyQuiescence([]object{cron}, []object{job}, []object{pod}); (err != nil) != test.wantBlocked {
				t.Fatalf("quiescence result = %v, want blocked = %v", err, test.wantBlocked)
			}
		})
	}
}

func signInMountFixture(claim string) []any {
	return []any{object{"name": "sign-in", "persistentVolumeClaim": object{"claimName": claim}}}
}

func TestSignInCopyGenerationRequiresThePinnedLaneAndOneLiteral(t *testing.T) {
	tests := []struct {
		name, image string
		env         []any
		want        string
	}{
		{name: "declared generation", image: signInCopyImage, want: "2",
			env: []any{object{"name": "SIGN_IN_GENERATION", "value": "2"}}},
		{name: "different image", image: "unreviewed",
			env: []any{object{"name": "SIGN_IN_GENERATION", "value": "2"}}},
		{name: "indirect generation", image: signInCopyImage,
			env: []any{object{"name": "SIGN_IN_GENERATION", "valueFrom": object{}}}},
		{name: "duplicate generation", image: signInCopyImage,
			env: []any{object{"name": "SIGN_IN_GENERATION", "value": "1"}, object{"name": "SIGN_IN_GENERATION", "value": "2"}}},
	}
	for _, trial := range tests {
		t.Run(trial.name, func(t *testing.T) {
			cron := object{"spec": object{"jobTemplate": object{"spec": object{
				"template": object{"spec": object{"containers": []any{object{
					"name": "run", "image": trial.image, "env": trial.env,
				}}}},
			}}}}
			got, err := signInCopyGeneration(cron)
			if got != trial.want || (err == nil) != (trial.want != "") {
				t.Fatalf("generation = %q, error = %v, want %q", got, err, trial.want)
			}
		})
	}
}
