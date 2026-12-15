package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const corootPrometheusReplayJournalPrefix = "longhorn-v2-coroot-prometheus-replay-"

type corootPrometheusReplayRecord struct {
	Run, Source, Phase string
	Original           corootPrometheusSource
	Archive            corootPrometheusOffsiteArchive
	Recovered          corootPrometheusOffsiteData
	VerifiedAt         int64
	Memory             corootPrometheusArchiveMemory `json:",omitzero"`
}

func (r corootPrometheusReplayRecord) valid() bool {
	a, d := r.Archive, r.Recovered
	ns := corootPrometheusReplayPrefix + r.Run
	_, err := time.Parse(time.RFC3339Nano, r.Original.StartedAt)
	if !validBenchmarkOwner(r.Run, r.Source) || err != nil || !r.Memory.valid(r.Source, a.Started) ||
		(r.Phase != "samples-matched" && r.Phase != "scratch-retired") ||
		!stageResourceMatches(r.Original.Deployment, corootPrometheusDeployment, corootPrometheusNamespace) ||
		!stageResourceMatches(r.Original.Owner, "coroot", corootPrometheusNamespace) ||
		!postgresContainerID.MatchString(r.Original.Container) || r.Original.DeploymentGeneration == 0 ||
		r.Original.Volume.Claim != corootPrometheusClaim || r.Original.Volume.Namespace != corootPrometheusNamespace ||
		a.Claim != (benchmarkResource{Name: r.Original.Volume.Claim, UID: r.Original.Volume.ClaimUID, Namespace: corootPrometheusNamespace}) ||
		a.Pod != r.Original.Pod || !corootPrometheusArchivedPod.MatchString(a.Pod.Name) ||
		!stageResourceMatches(a.Pod, a.Pod.Name, corootPrometheusNamespace) || !a.Backup.valid() ||
		!validCorootPrometheusHistoryTime(a.History.Time) || !retentionDigest.MatchString(a.History.Digest) ||
		a.History.Series < 1 || a.History.Samples < a.History.Series ||
		a.Started.After(a.Completed) || a.History.Time != a.Started.Add(-corootPrometheusOffsiteSampleLag).Unix() ||
		r.VerifiedAt < a.Completed.Unix() || r.VerifiedAt-a.Completed.Unix() > int64((48*time.Hour)/time.Second) ||
		!stageResourceMatches(d.Restore, ns, "velero") || !stageResourceMatches(d.Pod, a.Pod.Name, ns) ||
		!stageResourceMatches(d.Claim, corootPrometheusReplayClaim, ns) ||
		!stageResourceMatches(d.Transfer, d.Transfer.Name, "velero") ||
		!stageResourceMatches(d.PV, d.PV.Name, "") || d.PV.Name == r.Original.Volume.PV ||
		!stageResourceMatches(d.Volume, d.PV.Name, "longhorn-system") ||
		!stageResourceMatches(d.Attachment, d.Attachment.Name, "") ||
		!kubeName.MatchString(d.Transfer.Name) || !kubeName.MatchString(d.PV.Name) || !kubeName.MatchString(d.Attachment.Name) ||
		d.Process == r.Original.Container || !postgresContainerID.MatchString(d.Process) {
		return false
	}
	seen := map[string]bool{}
	for _, uid := range []string{
		a.Claim.UID, a.Pod.UID, r.Original.Volume.PVUID, r.Original.Attachment.UID,
		a.Backup.Transfer.UID, a.Backup.Parent.UID, a.Backup.Repository.UID, a.Backup.Location.UID,
		d.Restore.UID, d.Transfer.UID, d.Pod.UID, d.Claim.UID, d.PV.UID, d.Volume.UID, d.Attachment.UID,
	} {
		if !isolationUID.MatchString(uid) || seen[uid] {
			return false
		}
		seen[uid] = true
	}
	return true
}

func (r corootPrometheusReplayRecord) payload() (string, error) {
	if !r.valid() {
		return "", errCorootPrometheusOffsiteArchive
	}
	encoded, err := json.Marshal(r)
	return string(encoded), err
}

func readCorootPrometheusReplayRecord(cm object) (corootPrometheusReplayRecord, string, error) {
	var zero, record corootPrometheusReplayRecord
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") ||
		len(valueObject(cm, "data")) != 1 || value(cm, "metadata", "ownerReferences") != nil ||
		len(raw) > 24<<10 || json.Unmarshal([]byte(raw), &record) != nil ||
		text(cm, "metadata", "name") != corootPrometheusReplayJournalPrefix+record.Run ||
		text(cm, "metadata", "annotations", corootPrometheusReplayOwner) != record.Run+":"+record.Source {
		return zero, "", errCorootPrometheusOffsiteArchive
	}
	encoded, err := record.payload()
	if err != nil || raw != encoded {
		return zero, "", errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	return record, fmt.Sprintf("%x", sha256.Sum256([]byte(raw))), nil
}
