package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

const (
	fleetDMMySQLObservationOperation = "observe-fleetdm-mysql-v2"
	fleetDMNamespace                 = "fleetdm"
	fleetDMMySQLController           = "fleetdm-mysql"
	fleetDMMySQLPod                  = "fleetdm-mysql-0"
	fleetDMMySQLClaim                = "data-fleetdm-mysql-0"
	fleetDMMySQLDataDirectory        = "/var/lib/mysql"
	fleetDMMySQLSize                 = "20Gi"
	fleetDMMySQLChartVersion         = "v7.0.34"
	fleetDMMySQLImage                = "docker.io/library/mysql@sha256:8dbcf531a03aade657e181b9cf2f1d1803ce621a1d55610cb44cb531ab7d7db6"
	fleetDMMySQLMetadataCommand      = `test "$MYSQL_USER" = fleet_server
test -n "$MYSQL_PASSWORD"
test "$MYSQL_DATABASE" = fleet
test "$(readlink -f /var/lib/mysql)" = /var/lib/mysql
MYSQL_PWD="$MYSQL_PASSWORD" exec mysql --protocol=socket --user="$MYSQL_USER" --database=fleet --batch --skip-column-names --execute="$1"`
	fleetDMMySQLMetadataQuery = `SET SESSION TRANSACTION READ ONLY;
SELECT @@server_uuid, SUBSTRING_INDEX(@@version, '-', 1),
       @@global.read_only = 0 AND @@global.super_read_only = 0,
       SUBSTRING_INDEX(CURRENT_USER(), '@', 1) = 'fleet_server',
       (SELECT COUNT(*) FROM information_schema.tables
        WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE'
          AND CONCAT(table_schema, '.', table_name) IN ('fleet.hosts', 'fleet.users')),
       @@global.datadir;`
	fleetDMCopySourceObservation = `export LC_ALL=C
if ! fleet_copy_source_layout "$1"; then
  printf '%s\n' source-layout
else
  issue=$(fleet_copy_source_ownership_issue "$1")
  printf '%s\n' "${issue:-qualified}"
fi`
)

var errFleetDMMySQLSource = errors.New("the running Fleet MySQL source cannot be verified")

type fleetDMMySQLSource struct {
	HelmRelease, Controller, Pod, Attachment benchmarkResource
	Node, Revision, Container, StartedAt     string
	Generation                               float64
	Restarts                                 uint64
	Volume                                   providerVolumeClaim
}

func authorizeFleetDMMySQLObservation(getenv func(string) string) error {
	if getenv("LONGHORN_V2_OPERATION") != fleetDMMySQLObservationOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" ||
		!validBenchmarkOwner(getenv("GITHUB_RUN_ID"), getenv("LONGHORN_FLEETDM_OBSERVATION_SOURCE")) {
		return errFleetDMMySQLSource
	}
	return authorizeWorkflow(getenv, fleetDMMySQLObservationOperation)
}

func observeFleetDMMySQL(ctx context.Context, c client, source string) (string, error) {
	_, digest, err := bindFleetDMMySQLObservation(ctx, c, source)
	return digest, err
}

func bindFleetDMMySQLObservation(ctx context.Context, c client, source string) (fleetDMMySQLSource, string, error) {
	before, confirmation, _, err := readFleetDMMySQLObservationScope(ctx, c, source)
	return before, confirmation, err
}

func readFleetDMMySQLObservationScope(ctx context.Context, c client, source string) (fleetDMMySQLSource, string, string, error) {
	var none fleetDMMySQLSource
	if c.context != "admin@prod" || !commandContextActive(ctx) {
		return none, "", "", errFleetDMMySQLSource
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return none, "", "", err
	}
	before, err := readFleetDMMySQLSource(ctx, c)
	if err != nil {
		return none, "", "", err
	}
	server, err := readFleetDMMySQLIdentity(ctx, c)
	if err != nil {
		return none, "", "", err
	}
	if err := readFleetDMMySQLCopySource(ctx, c); err != nil {
		return none, "", "", err
	}
	after, err := readFleetDMMySQLSource(ctx, c)
	if err != nil || after != before || sourceCurrent(ctx, c.run, source) != nil || !commandContextActive(ctx) {
		return none, "", "", errFleetDMMySQLSource
	}
	encoded, err := json.Marshal(struct {
		Version int
		Source  fleetDMMySQLSource
		Server  string
	}{Version: 1, Source: before, Server: server})
	if err != nil {
		return none, "", "", err
	}
	return before, fmt.Sprintf("%x", sha256.Sum256(encoded)), server, nil
}

func readFleetDMMySQLCopySource(ctx context.Context, c client) error {
	if c.context != "admin@prod" {
		return errFleetDMMySQLSource
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	raw, err := c.kubectl(ctx, nil, "exec", fleetDMMySQLPod, "--namespace="+fleetDMNamespace,
		"--container=mysql", "--pod-running-timeout=10s", "--", "/bin/bash", "-euc",
		fleetDMCopySourceChecks+fleetDMCopySourceObservation, "mysql-copy-read", fleetDMMySQLDataDirectory)
	if err == nil {
		switch string(raw) {
		case "qualified\n":
			return nil
		case "source-layout\n", "source-socket\n", "source-type\n", "source-owner\n", "source-group\n", "source-hardlink\n", "source-unreadable\n":
			return fmt.Errorf("the Fleet MySQL copy source failed its %s check", strings.TrimSuffix(string(raw), "\n"))
		}
	}
	return errors.New("the Fleet MySQL copy source metadata is unverified")
}

func readFleetDMMySQLIdentity(ctx context.Context, c client) (string, error) {
	return readFleetDMMySQLIdentityAtVersion(ctx, c, "8.4.10")
}

func readFleetDMMySQLIdentityAtVersion(ctx context.Context, c client, version string) (string, error) {
	if c.context != "admin@prod" || (version != "8.4.10" && version != "8.4.11") {
		return "", errFleetDMMySQLSource
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	raw, err := c.kubectl(ctx, nil, "exec", fleetDMMySQLPod, "--namespace="+fleetDMNamespace,
		"--container=mysql", "--pod-running-timeout=10s", "--", "/bin/sh", "-euc",
		fleetDMMySQLMetadataCommand, "mysql-read", fleetDMMySQLMetadataQuery)
	if err != nil {
		return "", errFleetDMMySQLSource
	}
	return parseFleetDMMySQLIdentity(raw, version)
}

func parseFleetDMMySQLIdentity(raw []byte, version string) (string, error) {
	if len(raw) > 160 {
		return "", errFleetDMMySQLSource
	}
	fields := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\t")
	if len(fields) != 6 || !isolationUID.MatchString(fields[0]) || fields[1] != version ||
		fields[2] != "1" || fields[3] != "1" || fields[4] != "2" ||
		strings.TrimSuffix(fields[5], "/") != fleetDMMySQLDataDirectory {
		return "", errFleetDMMySQLSource
	}
	return fields[0], nil
}

func readFleetDMMySQLSource(ctx context.Context, c client) (fleetDMMySQLSource, error) {
	return readFleetDMMySQLSourceWithPause(ctx, c, nil)
}

func readFleetDMMySQLSourceWithPause(ctx context.Context, c client, cutover *fleetDMCutoverRecord) (fleetDMMySQLSource, error) {
	var none, current fleetDMMySQLSource
	release, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil || !recoveredNativeObject(release, "helm.toolkit.fluxcd.io/v2", "HelmRelease", fleetDMNamespace) ||
		text(release, "metadata", "name") != fleetDMNamespace ||
		text(release, "spec", "chart", "spec", "version") != fleetDMMySQLChartVersion ||
		text(release, "status", "lastAttemptedRevision") != fleetDMMySQLChartVersion {
		return none, errFleetDMMySQLSource
	}
	if cutover == nil {
		if value(release, "spec", "suspend") == true ||
			value(release, "metadata", "generation") != value(release, "status", "observedGeneration") ||
			!conditionsTrue(valueObject(release, "status"), "Ready") {
			return none, errFleetDMMySQLSource
		}
	} else if !fleetDMOwnedPause(release, cutover.Witness.Original.HelmRelease, cutover.Run, cutover.Source) {
		return none, errFleetDMMySQLSource
	}
	sts, err := c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	if err != nil || !recoveredNativeObject(sts, "apps/v1", "StatefulSet", fleetDMNamespace) ||
		text(sts, "metadata", "name") != fleetDMMySQLController || !fleetDMMySQLStatefulSource(sts) {
		return none, errFleetDMMySQLSource
	}
	current.HelmRelease, current.Controller = benchmarkIdentity(release), benchmarkIdentity(sts)
	current.Revision = text(sts, "status", "currentRevision")
	current.Generation, _ = value(sts, "metadata", "generation").(float64)
	pod, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMMySQLPod, false)
	if err != nil || !recoveredNativeObject(pod, "v1", "Pod", fleetDMNamespace) || !fleetDMMySQLPodOwnedBy(pod, current.Controller) ||
		text(pod, "metadata", "name") != fleetDMMySQLPod || text(pod, "metadata", "labels", "controller-revision-hash") != current.Revision ||
		text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) || !fleetDMMySQLMountsSource(pod) {
		return none, errFleetDMMySQLSource
	}
	current.Pod, current.Node = benchmarkIdentity(pod), text(pod, "spec", "nodeName")
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if !kubeNamespace.MatchString(current.Node) || len(statuses) != 1 {
		return none, errFleetDMMySQLSource
	}
	status, _ := statuses[0].(object)
	current.Container, current.StartedAt = text(status, "containerID"), text(status, "state", "running", "startedAt")
	started, startErr := time.Parse(time.RFC3339Nano, current.StartedAt)
	var known bool
	current.Restarts, known = nativeObservationUint(value(status, "restartCount"))
	if text(status, "name") != "mysql" || text(status, "imageID") != fleetDMMySQLImage || value(status, "ready") != true ||
		!postgresContainerID.MatchString(current.Container) || startErr != nil || started.IsZero() || !known {
		return none, errFleetDMMySQLSource
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, fleetDMMySQLClaim, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", fleetDMNamespace) ||
		text(claim, "metadata", "name") != fleetDMMySQLClaim || text(claim, "spec", "storageClassName") != "hcloud" {
		return none, errFleetDMMySQLSource
	}
	pv, err := c.get(ctx, "persistentvolume", "", text(claim, "spec", "volumeName"), false)
	if err != nil || !recoveredNativeObject(pv, "v1", "PersistentVolume", "") || text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
		return none, errFleetDMMySQLSource
	}
	bound, err := selectProviderVolumeClaims([]object{pv}, []object{claim})
	if err != nil || len(bound) != 1 || bound[0].RequestedBytes != 20*recoveryGiB {
		return none, errFleetDMMySQLSource
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return none, errFleetDMMySQLSource
	}
	current.Volume = bound[0]
	current.Attachment, err = bindProviderVolumeAttachment(attachments, current.Volume.PV, current.Node)
	if err != nil {
		return none, errFleetDMMySQLSource
	}
	return current, nil
}

func fleetDMMySQLPodOwnedBy(pod object, controller benchmarkResource) bool {
	owners, _ := value(pod, "metadata", "ownerReferences").([]any)
	if len(owners) != 1 {
		return false
	}
	owner, _ := owners[0].(object)
	return text(owner, "apiVersion") == "apps/v1" && text(owner, "kind") == "StatefulSet" &&
		text(owner, "name") == controller.Name && text(owner, "uid") == controller.UID &&
		value(owner, "controller") == true
}

func fleetDMMySQLStatefulSource(sts object) bool {
	generation, known := value(sts, "metadata", "generation").(float64)
	revision := text(sts, "status", "currentRevision")
	templates, _ := value(sts, "spec", "volumeClaimTemplates").([]any)
	if !known || generation < 1 || revision == "" || text(sts, "status", "updateRevision") != revision || len(templates) != 1 ||
		value(sts, "status", "observedGeneration") != generation ||
		value(sts, "spec", "replicas") != float64(1) || value(sts, "status", "readyReplicas") != float64(1) ||
		text(sts, "metadata", "labels", "helm.toolkit.fluxcd.io/name") != fleetDMNamespace ||
		text(sts, "metadata", "labels", "helm.toolkit.fluxcd.io/namespace") != fleetDMNamespace ||
		text(sts, "spec", "persistentVolumeClaimRetentionPolicy", "whenDeleted") != "Retain" ||
		text(sts, "spec", "persistentVolumeClaimRetentionPolicy", "whenScaled") != "Retain" {
		return false
	}
	template, _ := templates[0].(object)
	return text(template, "metadata", "name") == "data" && text(template, "spec", "storageClassName") == "hcloud" &&
		text(template, "spec", "resources", "requests", "storage") == fleetDMMySQLSize
}

func fleetDMMySQLMountsSource(pod object) bool {
	volumes, _ := value(pod, "spec", "volumes").([]any)
	containers, _ := value(pod, "spec", "containers").([]any)
	if len(containers) != 1 {
		return false
	}
	container, _ := containers[0].(object)
	if text(container, "name") != "mysql" || !absentOrEmptyArray(value(container, "volumeDevices")) {
		return false
	}
	mounts, _ := value(container, "volumeMounts").([]any)
	source, mounted := 0, 0
	for _, entry := range volumes {
		volume, _ := entry.(object)
		if text(volume, "name") == "data" && text(volume, "persistentVolumeClaim", "claimName") == fleetDMMySQLClaim &&
			value(volume, "persistentVolumeClaim", "readOnly") != true {
			source++
		}
	}
	for _, entry := range mounts {
		mount, _ := entry.(object)
		mountPath := path.Clean(text(mount, "mountPath"))
		if !path.IsAbs(mountPath) {
			return false
		}
		switch {
		case mountPath == fleetDMMySQLDataDirectory:
			propagation := text(mount, "mountPropagation")
			if text(mount, "name") != "data" || text(mount, "mountPath") != fleetDMMySQLDataDirectory ||
				value(mount, "readOnly") == true || text(mount, "subPath") != "" || text(mount, "subPathExpr") != "" ||
				propagation != "" && propagation != "None" {
				return false
			}
			mounted++
		case mountPath == "/", strings.HasPrefix(mountPath, fleetDMMySQLDataDirectory+"/"),
			strings.HasPrefix(fleetDMMySQLDataDirectory, mountPath+"/"):
			return false
		}
	}
	return source == 1 && mounted == 1
}
