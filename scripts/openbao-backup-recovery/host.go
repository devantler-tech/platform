package main

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

const mirrorImage = "quay.io/minio/aistor/mc:RELEASE.2026-03-12T04-18-55Z@sha256:6c33dc0fbf65c362be95003cd010ed95a41c556500833ea139f86de40c4c4e9f"

type target struct{ Endpoint, Bucket, AccessKey, SecretKey string }

// fixedObject reads only the named deployment facts, never a target from user text.
func fixedObject(raw []byte, kind, namespace, name string) (map[string]string, error) {
	var v struct {
		Kind     string                           `json:"kind"`
		Metadata struct{ Name, Namespace string } `json:"metadata"`
		Data     map[string]string                `json:"data"`
	}
	if len(raw) == 0 || len(raw) > 1<<20 || json.Unmarshal(raw, &v) != nil || v.Kind != kind || v.Metadata.Name != name || v.Metadata.Namespace != namespace || v.Data == nil {
		return nil, errEvidence
	}
	if kind == "Secret" {
		for k, value := range v.Data {
			decoded, err := base64.StdEncoding.Strict().DecodeString(value)
			if err != nil {
				return nil, errEvidence
			}
			v.Data[k] = string(decoded)
		}
	}
	return v.Data, nil
}

// backupTargets follows the exact Flux substitution precedence and fixed R2
// credential sources. OpenBao's snapshots live in the recovery bucket
// (r2_recovery_bucket) and are read with the credential vault-snapshot-r2
// syncs. Velero's archives stay in the shared bucket (r2_bucket) and are read
// with the shared credential the variables-cluster Secret holds.
func backupTargets(base, cluster, secret, keys []byte) (snapshots, archives target, err error) {
	values := map[string]string{}
	for _, item := range []struct {
		raw        []byte
		kind, name string
	}{{base, "ConfigMap", "variables-base"}, {cluster, "ConfigMap", "variables-cluster"}, {secret, "Secret", "variables-cluster"}} {
		data, err := fixedObject(item.raw, item.kind, "flux-system", item.name)
		if err != nil {
			return target{}, target{}, errEvidence
		}
		for key, value := range data {
			values[key] = value
		}
	}
	credentials, err := fixedObject(keys, "Secret", "openbao", "vault-snapshot-r2")
	if err != nil {
		return target{}, target{}, errEvidence
	}
	endpoint := strings.TrimSuffix(values["r2_endpoint"], "/")
	snapshots = target{Endpoint: endpoint, Bucket: values["r2_recovery_bucket"], AccessKey: credentials["access_key_id"], SecretKey: credentials["secret_access_key"]}
	archives = target{Endpoint: endpoint, Bucket: values["r2_bucket"], AccessKey: values["r2_access_key_id"], SecretKey: values["r2_secret_access_key"]}
	if !validTarget(snapshots) || !validTarget(archives) {
		return target{}, target{}, errEvidence
	}
	return snapshots, archives, nil
}

// validTarget admits only a Cloudflare R2 origin, one plain bucket name and a
// well-formed key pair.
func validTarget(t target) bool {
	return regexp.MustCompile(`^https://[a-f0-9]{32}(?:\.eu)?\.r2\.cloudflarestorage\.com$`).MatchString(t.Endpoint) &&
		regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`).MatchString(t.Bucket) && !strings.Contains(t.Bucket, "..") &&
		regexp.MustCompile(`^[A-Za-z0-9]{20,64}$`).MatchString(t.AccessKey) &&
		regexp.MustCompile(`^[A-Za-z0-9+/=]{32,128}$`).MatchString(t.SecretKey)
}

// freshRecoveryWindow requires a recently completed consumer of the replacement storage.
func freshRecoveryWindow(raw []byte, now time.Time) (time.Time, time.Time, error) {
	// Active custody can be newer than the one-time copy's snapshot. Its full
	// records must survive an actual restore from the newest bounded independent
	// backup, with no user-supplied producer window. Legacy copy keeps its exact
	// completed-job binding below.
	if canonicalRecoverySet() {
		if len(raw) != 0 || now.IsZero() {
			return time.Time{}, time.Time{}, errEvidence
		}
		return now.Add(-24 * time.Hour), now.Add(5 * time.Minute), nil
	}
	var job struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name, Namespace   string
			DeletionTimestamp *string `json:"deletionTimestamp"`
		} `json:"metadata"`
		Spec struct {
			Deadline int `json:"activeDeadlineSeconds"`
			Template struct {
				Spec struct {
					ServiceAccount string `json:"serviceAccountName"`
					Automount      *bool  `json:"automountServiceAccountToken"`
					Volumes        []struct {
						Name  string
						Claim *struct {
							Name string `json:"claimName"`
						} `json:"persistentVolumeClaim"`
					} `json:"volumes"`
					Containers []struct {
						Name, Image string
						Env         []struct{ Name, Value string }
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
		Status struct {
			Start      time.Time `json:"startTime"`
			End        time.Time `json:"completionTime"`
			Succeeded  int       `json:"succeeded"`
			Conditions []struct{ Type, Status string }
		} `json:"status"`
	}
	refuse := func() (time.Time, time.Time, error) { return time.Time{}, time.Time{}, errEvidence }
	if len(raw) == 0 || len(raw) > 1<<20 || json.Unmarshal(raw, &job) != nil || job.Kind != "Job" || job.Metadata.Name != "vault-snapshot-init" || job.Metadata.Namespace != "openbao" || job.Metadata.DeletionTimestamp != nil || job.Spec.Deadline != 3600 {
		return refuse()
	}
	pod := job.Spec.Template.Spec
	if pod.ServiceAccount != "vault-snapshot" || pod.Automount == nil || *pod.Automount {
		return refuse()
	}
	volumes, mirrors := 0, 0
	for _, v := range pod.Volumes {
		if v.Name == "snapshots" {
			if v.Claim == nil || (v.Claim.Name != "vault-snapshots-recovery" &&
				v.Claim.Name != "vault-snapshots-recovery-v2") {
				return refuse()
			}
			volumes++
		}
	}
	for _, c := range pod.Containers {
		if c.Name != "mirror" {
			continue
		}
		if c.Image != mirrorImage {
			return refuse()
		}
		strict := 0
		for _, env := range c.Env {
			if env.Name == "REQUIRE_REMOTE_SNAPSHOT" {
				if env.Value != "true" {
					return refuse()
				}
				strict++
			}
		}
		if strict != 1 {
			return refuse()
		}
		mirrors++
	}
	complete := 0
	for _, condition := range job.Status.Conditions {
		if condition.Type == "Failed" && condition.Status == "True" {
			return refuse()
		}
		if condition.Type == "Complete" && condition.Status == "True" {
			complete++
		}
	}
	start, end := job.Status.Start, job.Status.End
	if volumes != 1 || mirrors != 1 || complete != 1 || job.Status.Succeeded != 1 || start.IsZero() || end.IsZero() || end.Before(start) || start.Before(now.Add(-24*time.Hour)) || end.After(now.Add(5*time.Minute)) {
		return refuse()
	}
	return start, end, nil
}
