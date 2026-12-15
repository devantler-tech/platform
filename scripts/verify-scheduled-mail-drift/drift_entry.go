package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"time"

	"github.com/devantler-tech/platform/internal/maildrift"
)

const (
	driftOperation = "verify-scheduled-mail-drift"
	driftWriterEnv = "EMAIL_DRIFT_WRITER_API_KEY"
)

var driftRunID = regexp.MustCompile(`^[0-9]{5,20}$`)

func runDriftEntry(ctx context.Context, env func(string) string, writer []byte, run executor, send inputExecutor,
	pause func(context.Context) error, now func() time.Time, out io.Writer,
) int {
	defer clear(writer)
	if env("GITHUB_REPOSITORY") != "devantler-tech/platform" || env("GITHUB_EVENT_NAME") != "workflow_dispatch" ||
		env("GITHUB_REF") != "refs/heads/main" || env("GITHUB_RUN_ATTEMPT") != "1" ||
		env("GITHUB_ACTOR") != "devantler" || env("GITHUB_TRIGGERING_ACTOR") != "devantler" ||
		env("RUNNER_ENVIRONMENT") != "github-hosted" ||
		env("GITHUB_WORKFLOW_REF") != "devantler-tech/platform/.github/workflows/verify-scheduled-mail-drift.yaml@refs/heads/main" ||
		env("PROD_OPERATION") != driftOperation || env("PROD_OPERATION_CONFIRM") != driftOperation ||
		!driftRunID.MatchString(env("GITHUB_RUN_ID")) || len(writer) != 0 && !maildrift.ValidWriterKey(writer) {
		_, _ = io.WriteString(out, "MAIL_DRIFT_EXERCISE=UNVERIFIED stage=dispatch-or-writer-key\n")
		return 3
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		_, _ = io.WriteString(out, "MAIL_DRIFT_EXERCISE=UNVERIFIED stage=registration-id\n")
		return 3
	}
	clientID := fmt.Sprintf("%s%s-%x", maildrift.ClientPrefix, env("GITHUB_RUN_ID"), nonce)
	if err := collectScheduledMailDrift(ctx, clientID, writer, run, send, pause, now); err != nil {
		_, _ = fmt.Fprintf(out, "MAIL_DRIFT_EXERCISE=UNVERIFIED: %v\n", err)
		return 1
	}
	if _, err := io.WriteString(out, "MAIL_DRIFT_EXERCISE=PASS scheduled=DETECTED registration=REMOVED\n"); err != nil {
		return 3
	}
	return 0
}

func nextDriftWindow(now time.Time) time.Time {
	utc := now.UTC()
	tick := utc.Truncate(time.Hour).Add(37 * time.Minute)
	if remaining := tick.Sub(utc); remaining < 30*time.Second || remaining > 3*time.Minute {
		return time.Time{}
	}
	return tick
}

func collectScheduledMailDrift(ctx context.Context, clientID string, writer []byte, run executor, send inputExecutor,
	pause func(context.Context) error, now func() time.Time,
) error {
	target := nextDriftWindow(now())
	if target.IsZero() {
		return errors.New("exercise is outside the safe lead time for the scheduled check")
	}
	cron, image, err := readDriftCron(ctx, run)
	last := target.Add(-time.Hour)
	baselineLog := maildrift.CapabilityLog + "\n" + driftClearLog
	if err != nil || len(cron.Status.Active) != 0 || !cron.Status.LastScheduleTime.Equal(last) ||
		expectDriftJobLog(ctx, run, &cron, last, "complete", baselineLog) != nil {
		return errors.New("previous scheduled clean check did not verify exercise registration support")
	}
	binding, err := readDriftPod(ctx, run, image)
	if err != nil {
		return err
	}
	observationDeadline := target.Add(2 * time.Minute)
	if len(writer) == 0 && !binding.stagedWriterExpiry.After(observationDeadline.Add(driftCleanupTimeout)) {
		return errors.New("serving mail exercise writer is not verified through observation and cleanup")
	}
	client := driftJMAP{
		run: run, send: send, image: image, binding: binding, authorization: writer,
		clientID: clientID, expiresAt: target.Add(5 * time.Minute),
	}
	return exerciseMailDrift(ctx, driftControl{
		load: client.load,
		create: func(ctx context.Context) (string, error) {
			if !nextDriftWindow(now()).Equal(target) {
				return "", errors.New("scheduled check lead time elapsed")
			}
			return client.create(ctx)
		},
		remove: client.remove,
		observe: func(ctx context.Context) error {
			ctx, cancel := context.WithDeadline(ctx, observationDeadline)
			defer cancel()
			for ctx.Err() == nil {
				_, state, err := readDriftJob(ctx, run, &cron, target)
				switch {
				case err != nil:
					return err
				case state == "failed":
					current, _, err := readDriftCron(ctx, run)
					if err != nil || current.Metadata.UID != cron.Metadata.UID ||
						!reflect.DeepEqual(current.Spec, cron.Spec) || !current.Status.LastScheduleTime.Equal(target) {
						return errors.New("scheduled template changed during the exercise")
					}
					return expectDriftJobLog(ctx, run, &cron, target, "failed", maildrift.DetectedLog)
				case state != "pending":
					return errors.New("scheduled check did not report the expected drift")
				}
				if err := pause(ctx); err != nil {
					return err
				}
			}
			return ctx.Err()
		},
	})
}
