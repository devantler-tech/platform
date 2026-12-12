package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	corootApplicationPreflightOperation = "observe-coroot-v2-application-cutover"
	corootApplicationMigrateOperation   = "migrate-coroot-application-v2"
	corootApplicationObserveInterrupted = "observe-coroot-v2-application-interruption"
	corootApplicationResumeOperation    = "resume-coroot-application-v2"
	corootApplicationRollbackOperation  = "rollback-coroot-application-v2"
)

var corootApplicationRunRead = regexp.MustCompile(`^repos/devantler-tech/platform/actions/runs/[1-9][0-9]{0,18}(/attempts/1)?$`)

type corootApplicationDispatch struct {
	Operation, Scope, PriorRun string
	Ordinal                    int
}

func authorizeCorootApplicationCutover(getenv func(string) string) (corootApplicationDispatch, error) {
	var zero corootApplicationDispatch
	operation, confirmation := getenv("LONGHORN_V2_OPERATION"), getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(confirmation, ":")
	if len(fields) < 2 || fields[0] != operation || (fields[1] != "0" && fields[1] != "1") ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return zero, errCorootApplicationCutover
	}
	ordinal, _ := strconv.Atoi(fields[1])
	input := corootApplicationDispatch{Operation: operation, Ordinal: ordinal}
	switch operation {
	case corootApplicationPreflightOperation, corootApplicationObserveInterrupted:
		if len(fields) != 2 {
			return zero, errCorootApplicationCutover
		}
	case corootApplicationMigrateOperation:
		if len(fields) != 3 || !retentionDigest.MatchString(fields[2]) {
			return zero, errCorootApplicationCutover
		}
		input.Scope = fields[2]
	case corootApplicationResumeOperation, corootApplicationRollbackOperation:
		if len(fields) != 4 || !retentionDigest.MatchString(fields[2]) || !validBenchmarkOwner(fields[3], getenv("GITHUB_SHA")) {
			return zero, errCorootApplicationCutover
		}
		input.Scope, input.PriorRun = fields[2], fields[3]
	default:
		return zero, errCorootApplicationCutover
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return zero, err
	}
	return input, nil
}

func dispatchCorootApplicationCutover(ctx context.Context, c client, getenv func(string) string) (result string, err error) {
	input, err := authorizeCorootApplicationCutover(getenv)
	token := getenv("HCLOUD_TOKEN")
	if err != nil || c.context != "admin@prod" || token == "" {
		return "", errors.Join(err, errCorootApplicationCutover)
	}
	ctx, cancel := context.WithTimeout(ctx, 55*time.Minute)
	defer cancel()
	run, source := getenv("GITHUB_RUN_ID"), getenv("GITHUB_SHA")
	c.readProviderVolume = func(ctx context.Context, handle string) (object, error) {
		return readOpenBaoProviderVolume(ctx, nil, token, handle)
	}
	if input.Operation == corootApplicationPreflightOperation || input.Operation == corootApplicationObserveInterrupted {
		c.run = corootApplicationCutoverReadCommand
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return "", err
	}
	if input.Operation == corootApplicationObserveInterrupted {
		journal, err := readCorootApplicationInterrupted(ctx, c, input.Ordinal)
		if err != nil {
			return "", err
		}
		scope, err := corootApplicationResumeScope(journal.record)
		if err != nil {
			return "", err
		}
		if err := sourceCurrent(ctx, c.run, source); err != nil {
			return "", err
		}
		return fmt.Sprintf("COROOT_APPLICATION_INTERRUPTION=VERIFIED ordinal=%d prior=%s scope=%s", input.Ordinal, journal.record.AttemptRun, scope), nil
	}
	if input.Operation == corootApplicationRollbackOperation {
		if _, err := rollbackCorootApplicationCutover(ctx, c, run, source, input.Ordinal, input.PriorRun, input.Scope); err != nil {
			return "", err
		}
		return fmt.Sprintf("COROOT_APPLICATION_ORIGINAL=RESTORED ordinal=%d claim=RETAINED", input.Ordinal), nil
	}
	talos, err := openInventoryTalosClient(ctx)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := talos.Close(); closeErr != nil {
			result, err = "", errors.Join(err, closeErr)
		}
	}()
	switch input.Operation {
	case corootApplicationPreflightOperation:
		plan, _, err := prepareCorootApplicationCutover(ctx, c, talos.MachineClient, run, source, input.Ordinal)
		if err != nil {
			return "", err
		}
		scope, err := corootApplicationCutoverConfirmation(plan)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("COROOT_APPLICATION_CUTOVER_SCOPE=VERIFIED ordinal=%d scope=%s offsite=VERIFIED", input.Ordinal, scope), nil
	case corootApplicationMigrateOperation:
		_, err = runCorootApplicationCutover(ctx, c, talos.MachineClient, run, source, input.Ordinal, input.Scope)
	case corootApplicationResumeOperation:
		_, err = resumeCorootApplicationCutover(ctx, c, talos.MachineClient, run, source, input.Ordinal, input.PriorRun, input.Scope)
	default:
		return "", errCorootApplicationCutover
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("COROOT_APPLICATION_REPLACEMENT=VERIFIED ordinal=%d engine=v2 replicaDomains=3 originalStorage=RETAINED", input.Ordinal), nil
}

func corootApplicationCutoverReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil || !corootApplicationCutoverReadAllowed(program, args...) || !commandContextActive(ctx) {
		return nil, errCorootApplicationCutover
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func corootApplicationCutoverReadAllowed(program string, args ...string) bool {
	if inventoryReadAllowed(program, args...) {
		return true
	}
	switch program {
	case "gh":
		return len(args) == 2 && args[0] == "api" && corootApplicationRunRead.MatchString(args[1])
	case "talosctl":
		if len(args) < 4 || !strings.HasPrefix(args[0], "--nodes=") || args[1] != "get" || args[len(args)-1] != "--output=json" {
			return false
		}
		address, err := netip.ParseAddr(strings.TrimPrefix(args[0], "--nodes="))
		if err != nil || !netip.MustParsePrefix("10.0.0.0/16").Contains(address) {
			return false
		}
		return (len(args) == 4 && args[2] == "disks") || (len(args) == 5 && args[2] == "volumestatus" && kubeName.MatchString(strings.ToLower(args[3])))
	case "kubectl":
		return corootApplicationKubernetesReadAllowed(args)
	default:
		return false
	}
}

func corootApplicationKubernetesReadAllowed(args []string) bool {
	if len(args) < 5 || !slices.Equal(args[:2], []string{"--context=admin@prod", "--request-timeout=20s"}) {
		return false
	}
	if slices.Equal(args[2:], []string{"auth", "whoami", "--output=json"}) {
		return true
	}
	if args[2] != "get" || !slices.Contains([]string{
		"node", "nodes", "nodes.longhorn.io", "volumes.longhorn.io", "replicas.longhorn.io", "engines.longhorn.io",
		"volumeattachments.longhorn.io", "orphans.longhorn.io", "settings.longhorn.io", "instancemanagers.longhorn.io",
		"pod", "pods", "configmap", "deployment", "statefulset", "poddisruptionbudget", "service", "coroots.coroot.com",
		"persistentvolume", "persistentvolumeclaim", "storageclass", "storageclasses.storage.k8s.io",
		"volumeattachments.storage.k8s.io", "endpointslices.discovery.k8s.io", "backupstoragelocations.velero.io",
		"backuprepositories.velero.io", "podvolumebackups.velero.io", "backups.velero.io",
	}, args[3]) {
		return false
	}
	args = args[4:]
	if kubeName.MatchString(args[0]) {
		args = args[1:]
	}
	if len(args) == 0 || args[0] != "--output=json" {
		return false
	}
	args = args[1:]
	if len(args) != 0 && slices.Contains([]string{"--namespace=observability", "--namespace=longhorn-system", "--namespace=velero"}, args[0]) {
		args = args[1:]
	}
	return len(args) == 0 || slices.Equal(args, []string{"--ignore-not-found"}) || slices.Equal(args, []string{"--all-namespaces"})
}
