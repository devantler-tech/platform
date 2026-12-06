package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

const driftCronName = "private-mail-drift-check"

const (
	driftClearLog = "Email configuration matches the declared configuration."
	driftFoundLog = "Email configuration drift in OAuthClient: it differs from the declared configuration or could not be read; the next start restores it."
)

type driftOwner struct {
	APIVersion, Kind, Name, UID string
	Controller                  bool
}

type driftPodTemplate struct{ Spec map[string]any }

type driftJobSpec struct {
	BackoffLimit, ActiveDeadlineSeconds *int
	Template                            driftPodTemplate
}

type driftCron struct {
	Metadata metadata
	Spec     struct {
		Schedule, TimeZone string
		Suspend            bool
		JobTemplate        struct{ Spec driftJobSpec }
	}
	Status struct {
		Active                               []metadata
		LastScheduleTime, LastSuccessfulTime time.Time
	}
}

type driftJobStatus struct {
	Failed, Succeeded int
	StartTime         time.Time
	Conditions        []struct{ Type, Status string }
}

type driftJob struct {
	Metadata struct {
		metadata
		Annotations     map[string]string
		OwnerReferences []driftOwner
	}
	Spec   driftJobSpec
	Status driftJobStatus
}

func driftJobName(scheduled time.Time) string {
	return fmt.Sprintf("%s-%d", driftCronName, scheduled.Unix()/60)
}

func driftJobState(cron *driftCron, job *driftJob, scheduled time.Time) (string, error) {
	bad := errors.New("job does not match the scheduled mail check")
	if job.Metadata.Name != driftJobName(scheduled) || job.Metadata.Namespace != "private-mail" ||
		job.Metadata.UID == "" || job.Metadata.Annotations["batch.kubernetes.io/cronjob-scheduled-timestamp"] != scheduled.UTC().Format(time.RFC3339) ||
		len(job.Metadata.OwnerReferences) != 1 {
		return "", bad
	}
	owner := job.Metadata.OwnerReferences[0]
	if owner.APIVersion != "batch/v1" || owner.Kind != "CronJob" || owner.Name != cron.Metadata.Name ||
		owner.UID != cron.Metadata.UID || !owner.Controller ||
		!reflect.DeepEqual(job.Spec, cron.Spec.JobTemplate.Spec) {
		return "", bad
	}
	for _, condition := range job.Status.Conditions {
		if condition.Status != "True" || (condition.Type != "Complete" && condition.Type != "Failed") {
			continue
		}
		if job.Status.StartTime.Before(scheduled) {
			return "", bad
		}
		switch {
		case condition.Type == "Complete" && job.Status.Succeeded == 1 && job.Status.Failed == 0:
			return "complete", nil
		case condition.Type == "Failed" && job.Status.Failed == 1 && job.Status.Succeeded == 0:
			return "failed", nil
		default:
			return "", bad
		}
	}
	return "pending", nil
}

func readDriftCron(ctx context.Context, run executor) (driftCron, string, error) {
	var cron driftCron
	raw, err := request(ctx, run, "get", "cronjob", driftCronName, "-n", "private-mail", "-o", "json")
	bad := errors.New("scheduled mail check is not the reviewed template")
	if err != nil || uniqueJSON(raw) != nil || json.Unmarshal(raw, &cron) != nil ||
		cron.Metadata.Name != driftCronName || cron.Metadata.Namespace != "private-mail" ||
		!uuidPattern.MatchString(cron.Metadata.UID) || cron.Spec.Schedule != "37 * * * *" ||
		cron.Spec.Suspend || (cron.Spec.TimeZone != "" && cron.Spec.TimeZone != "Etc/UTC") {
		return cron, "", bad
	}
	spec := cron.Spec.JobTemplate.Spec
	containers, ok := spec.Template.Spec["containers"].([]any)
	if !ok || len(containers) != 1 || spec.BackoffLimit == nil || *spec.BackoffLimit != 0 ||
		spec.Template.Spec["automountServiceAccountToken"] != false {
		return cron, "", bad
	}
	check, ok := containers[0].(map[string]any)
	if !ok {
		return cron, "", bad
	}
	image, _ := check["image"].(string)
	if check["name"] != "check" || !reflect.DeepEqual(check["command"], []any{
		"/usr/local/bin/private-mail-bootstrap", "check", "--url=http://$(PRIVATE_MAIL_MANAGEMENT_SERVICE_HOST):8080", "--api-key",
	}) || !driftImage(image) {
		return cron, "", bad
	}
	return cron, image, nil
}

func driftImage(image string) bool {
	name, digest, ok := strings.Cut(image, "@sha256:")
	return ok && (name == "ghcr.io/devantler-tech/platform-private-mail-bootstrap" ||
		name == "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate") && digestPattern.MatchString(digest)
}

func readDriftJob(ctx context.Context, run executor, cron *driftCron, scheduled time.Time) (driftJob, string, error) {
	var job driftJob
	raw, err := request(ctx, run, "get", "job", driftJobName(scheduled), "-n", "private-mail", "--ignore-not-found", "-o", "json")
	if err != nil {
		return job, "", errors.New("could not read the scheduled mail check")
	}
	if len(raw) == 0 {
		return job, "pending", nil
	}
	if uniqueJSON(raw) != nil || json.Unmarshal(raw, &job) != nil || !uuidPattern.MatchString(job.Metadata.UID) {
		return job, "", errors.New("invalid scheduled mail check")
	}
	state, err := driftJobState(cron, &job, scheduled)
	return job, state, err
}

func expectDriftJobLog(ctx context.Context, run executor, cron *driftCron, scheduled time.Time, state, line string) error {
	before, seen, err := readDriftJob(ctx, run, cron, scheduled)
	bad := errors.New("scheduled mail check result could not be verified")
	if err != nil || seen != state {
		return bad
	}
	output, err := request(ctx, run, "logs", "-n", "private-mail", "job/"+before.Metadata.Name, "-c", "check", "--tail=2")
	if err != nil || strings.TrimSpace(string(output)) != line {
		return bad
	}
	after, seen, err := readDriftJob(ctx, run, cron, scheduled)
	if err != nil || seen != state || after.Metadata.UID != before.Metadata.UID {
		return bad
	}
	return nil
}
