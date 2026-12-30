package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	nightlySchedule = "velero-daily-full"
	mailNamespace   = "private-mail"
	mailPod         = "private-mail-0"
	mailVolume      = "data-1x"
	copyTimeout     = 25 * time.Minute
)

// copyMail backs up the namespace of the mail server once, with the rules of the nightly backup, and
// proves that the files of the mail volume are in it. Its name and labels are not those of the
// nightly backup, so nothing that looks for the newest nightly backup finds it. It changes nothing
// that runs, and Velero deletes it after the same time as a nightly one.
func (o operation) copyMail(ctx context.Context) error {
	raw, err := o.call(ctx, "get", "schedules.velero.io", nightlySchedule, "-n", "velero", "-o", "json")
	if err != nil {
		return err
	}
	var schedule struct {
		Spec struct {
			Template map[string]any `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &schedule); err != nil {
		return fmt.Errorf("parse the nightly schedule: %w", err)
	}
	spec := schedule.Spec.Template
	if spec["defaultVolumesToFsBackup"] != true || spec["storageLocation"] == nil || spec["ttl"] == nil {
		return errors.New("the nightly backup does not copy files as expected")
	}
	spec["includedNamespaces"] = []string{mailNamespace}
	delete(spec, "excludedNamespaces")
	name := "mail-copy-" + o.now().UTC().Format("20060102150405")
	body, err := json.Marshal(map[string]any{
		"apiVersion": "velero.io/v1", "kind": "Backup",
		"metadata": map[string]any{"name": name, "namespace": "velero"},
		"spec":     spec,
	})
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "mail-copy")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, "backup.json")
	if err := os.WriteFile(file, body, 0o600); err != nil {
		return err
	}
	if _, err := o.call(ctx, "create", "-n", "velero", "-f", file); err != nil {
		return err
	}
	deadline := o.now().Add(copyTimeout)
	for {
		o.sleep(pollInterval)
		done, err := o.copyEnded(ctx, name)
		if done && err == nil {
			err = o.filesCopied(ctx, name)
		}
		if done {
			if err == nil {
				o.sayf("COPIED the mail volume: backup %s is complete, without errors\n", name)
			}
			return err
		}
		if !o.now().Before(deadline) {
			return errors.Join(fmt.Errorf("backup %s did not end within %s", name, copyTimeout), err)
		}
	}
}

// copyEnded reports whether the backup has ended, and an error unless it is complete. A failed read
// is not an end.
func (o operation) copyEnded(ctx context.Context, name string) (bool, error) {
	raw, err := o.call(ctx, "get", "backups.velero.io", name, "-n", "velero", "-o", "json")
	if err != nil {
		return false, err
	}
	var backup struct {
		Status struct {
			Phase  string `json:"phase"`
			Errors int    `json:"errors"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &backup); err != nil {
		return false, fmt.Errorf("parse the backup: %w", err)
	}
	switch phase := backup.Status.Phase; {
	case phase == "Completed" && backup.Status.Errors == 0:
		return true, nil
	case phase == "Completed" || strings.HasSuffix(phase, "Failed") || phase == "FailedValidation" || phase == "Deleting":
		return true, fmt.Errorf("backup %s ended as %q with %d errors", name, phase, backup.Status.Errors)
	}
	return false, nil
}

// filesCopied returns nil when the backup holds all files of the mail volume.
func (o operation) filesCopied(ctx context.Context, name string) error {
	type fileCopy struct {
		Spec struct {
			Volume string `json:"volume"`
			Pod    struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"pod"`
		} `json:"spec"`
		Status struct {
			Phase      string `json:"phase"`
			SnapshotID string `json:"snapshotID"`
			Progress   struct {
				Total int64 `json:"totalBytes"`
				Done  int64 `json:"bytesDone"`
			} `json:"progress"`
		} `json:"status"`
	}
	found, err := list[fileCopy](ctx, o, "podvolumebackups.velero.io", "-n", "velero", "-l", "velero.io/backup-name="+name)
	if err != nil {
		return err
	}
	complete := 0
	for _, f := range found {
		if f.Spec.Pod.Namespace != mailNamespace || f.Spec.Pod.Name != mailPod || f.Spec.Volume != mailVolume {
			continue
		}
		if f.Status.Phase == "Completed" && f.Status.SnapshotID != "" && f.Status.Progress.Total > 0 && f.Status.Progress.Done == f.Status.Progress.Total {
			complete++
		}
	}
	if complete != 1 {
		return fmt.Errorf("backup %s holds %d complete copies of the mail volume, not 1", name, complete)
	}
	return nil
}
