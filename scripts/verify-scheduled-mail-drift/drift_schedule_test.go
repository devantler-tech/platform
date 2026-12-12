package main

import (
	"testing"
	"time"
)

func TestDriftJobMustBeTheScheduledCheck(t *testing.T) {
	scheduled := time.Date(2026, 12, 6, 2, 37, 0, 0, time.UTC)
	spec := func(image string) driftJobSpec {
		return driftJobSpec{Template: driftPodTemplate{Spec: map[string]any{"containers": []any{map[string]any{"name": "check", "image": image}}}}}
	}
	cron := driftCron{Metadata: metadata{Name: driftCronName, Namespace: "private-mail", UID: "test-cron"}}
	cron.Spec.JobTemplate.Spec = spec("example.test/stalwart")
	makeJob := func() *driftJob {
		job := &driftJob{
			Spec: spec("example.test/stalwart"),
			Status: driftJobStatus{
				Failed: 1, StartTime: scheduled.Add(time.Second),
				Conditions: []struct{ Type, Status string }{{Type: "Failed", Status: "True"}},
			},
		}
		job.Metadata.metadata = metadata{Name: driftJobName(scheduled), Namespace: "private-mail", UID: "test-job"}
		job.Metadata.Annotations = map[string]string{"batch.kubernetes.io/cronjob-scheduled-timestamp": scheduled.Format(time.RFC3339)}
		job.Metadata.OwnerReferences = []driftOwner{{APIVersion: "batch/v1", Kind: "CronJob", Name: cron.Metadata.Name, UID: cron.Metadata.UID, Controller: true}}
		return job
	}
	for _, scenario := range []struct {
		name string
		edit func(*driftJob)
		want string
	}{
		{name: "scheduled failure", want: "failed"},
		{name: "job is running", edit: func(job *driftJob) { job.Status = driftJobStatus{} }, want: "pending"},
		{name: "missing schedule timestamp", edit: func(job *driftJob) { job.Metadata.Annotations = nil }},
		{name: "different owner", edit: func(job *driftJob) { job.Metadata.OwnerReferences[0].UID = "other" }},
		{name: "different check image", edit: func(job *driftJob) { job.Spec = spec("example.test/other") }},
		{name: "failure with no failed pod", edit: func(job *driftJob) { job.Status.Failed = 0 }},
		{name: "job started earlier", edit: func(job *driftJob) { job.Status.StartTime = scheduled.Add(-time.Minute) }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			job := makeJob()
			if scenario.edit != nil {
				scenario.edit(job)
			}
			got, err := driftJobState(&cron, job, scheduled)
			if got != scenario.want || (err != nil) != (scenario.want == "") {
				t.Fatalf("got state %q, err=%v, want %q", got, err, scenario.want)
			}
		})
	}
}
