package main

import (
	"strconv"
	"strings"
	"time"
)

// The marker is installed by the running RustFS process. Observing it before
// shutdown ties the later absence check to this particular running epoch.
func rustFSMutationMarkerPod(r rustFSStageRecord, serving rustFSSource, run, source string) (object, error) {
	if !r.valid() || !r.Detached || !validBenchmarkOwner(run, source) || run == r.Run || run == r.AttemptRun ||
		serving.Claim != r.Original || serving.PV != r.OriginalPV || serving.Volume != r.OriginalVolume ||
		!inventoryTarget.MatchString(serving.Node) || !postgresContainerID.MatchString(serving.Container) {
		return nil, errRustFSCopy
	}
	const script = `set -euo pipefail
test "$(id -u)" = 10001
test "$(id -g)" = 10001
awk '$5=="/source" { n++; if (index("," $6 ",", ",ro,")) ro++ } END { exit !(n==1 && ro==1) }' /proc/self/mountinfo
metadata=/source/.rustfs.sys
marker=$metadata/unclean-shutdown
[[ -d "$metadata" && ! -L "$metadata" && -f "$marker" && ! -L "$marker" && -r "$marker" ]]
size=$(stat -c '%s' "$marker")
[[ "$size" -gt 0 && "$size" -le 16 ]]
stamp=$(cat "$marker")
[[ "$stamp" =~ ^[1-9][0-9]{0,15}$ ]]
printf 'RUSTFS_SHUTDOWN_MARKER=%s\n' "$stamp"
`
	mounts := []any{object{"name": "source", "mountPath": "/source", "readOnly": true}}
	volumes := []any{object{"name": "source", "persistentVolumeClaim": object{"claimName": r.Original.Name, "readOnly": true}}}
	return rustFSFilePod("marker", serving.Node, run, source, script, 180, mounts, volumes), nil
}

func rustFSCurrentShutdownMarker(log, started string, observed time.Time) (int64, error) {
	raw, found := strings.CutPrefix(strings.TrimSuffix(log, "\n"), "RUSTFS_SHUTDOWN_MARKER=")
	stamp, err := strconv.ParseInt(raw, 10, 64)
	start, startErr := time.Parse(time.RFC3339Nano, started)
	if !found || err != nil || startErr != nil || stamp <= 0 || raw != strconv.FormatInt(stamp, 10) ||
		stamp < start.Unix() || stamp > observed.Unix() {
		return 0, errRustFSCopy
	}
	return stamp, nil
}

const (
	rustFSCopyShutdownGrace   = 120
	rustFSCopyShutdownMessage = "The exact RustFS source Pod requires the reviewed migration shutdown grace."
)

// The ordinary ReplicaSet scale-down uses the Pod's configured grace period.
// The protected migration will close the same writer with a longer deadline
// and retain its native exit status before allowing the copy.
func rustFSCopyShutdownFence(pod benchmarkResource, run string) (object, error) {
	if !validCanonicalRunID(run) || pod.Namespace != rustFSNamespace || !isolationUID.MatchString(pod.UID) ||
		!kubeName.MatchString(pod.Name) || !strings.HasPrefix(pod.Name, rustFSWorkload+"-") {
		return nil, errRustFSCopy
	}
	match := "request.namespace == " + strconv.Quote(pod.Namespace) +
		" && oldObject != null && oldObject.metadata.name == " + strconv.Quote(pod.Name) +
		" && dyn(oldObject.metadata).uid == " + strconv.Quote(pod.UID)
	grace := "request.options != null && has(request.options.gracePeriodSeconds) && " +
		"request.options.gracePeriodSeconds == " + strconv.Itoa(rustFSCopyShutdownGrace)
	p := benchmarkReferencePolicy("lh-rustfs-shutdown-"+run, "", "v1", "Namespaced", []any{"pods"}, match, grace)
	spec := valueObject(p, "spec")
	rule := valueObject(spec, "matchConstraints")["resourceRules"].([]any)[0].(object)
	rule["operations"] = []any{"DELETE"}
	value(spec, "matchConditions").([]any)[0].(object)["name"] = "references-running-rustfs-source"
	value(spec, "validations").([]any)[0].(object)["message"] = rustFSCopyShutdownMessage
	return p, nil
}
