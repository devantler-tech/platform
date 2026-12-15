package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const (
	acquireAttachedV2Capacity = "attach-v2-capacity"
	attachedCapacityGB        = 56
	attachedCapacityNetRate   = 0.0572
)

var errAttachedCapacityAcquisition = errors.New("temporary V2 volume acquisition held; verify the protected intent and provider state before another attempt")

func attachedCapacityIntentName(selection string) string {
	return "platform-longhorn-v2-capacity-" + selection
}

func attachedCapacityAcquireCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input == nil && attachedV2CapacityReadAllowed(program, args) {
		return inventoryExecuteCommand(ctx, program, args...)
	}
	if program != "kubectl" || !slices.Equal(args, []string{
		"--context=admin@prod", "--request-timeout=20s", "create", "--filename=/dev/stdin", "--output=json",
	}) || !attachedCapacityIntentAllowed(input) {
		return nil, errAttachedCapacityAcquisition
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func attachedCapacityIntentAllowed(raw []byte) bool {
	var intent object
	if len(raw) > 8192 || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &intent) != nil {
		return false
	}
	data := valueObject(intent, "data")
	selection := text(data, "selection")
	_, server := attachedVolumeProviderID(text(data, "providerID"))
	digest, hasDigestPrefix := strings.CutPrefix(text(data, "artifact"), "sha256:")
	return len(intent) == 5 && len(valueObject(intent, "metadata")) == 2 && len(data) == 9 &&
		text(intent, "apiVersion") == "v1" && text(intent, "kind") == "ConfigMap" && value(intent, "immutable") == true &&
		attachedTemporaryPoolRole(selection) == "v1" && text(intent, "metadata", "name") == attachedCapacityIntentName(selection) &&
		text(intent, "metadata", "namespace") == "longhorn-system" &&
		validBenchmarkOwner(text(data, "run"), text(data, "source")) &&
		hasDigestPrefix && retentionDigest.MatchString(digest) && isolationUID.MatchString(text(data, "activation")) &&
		isolationUID.MatchString(text(data, "nodeUID")) && isolationUID.MatchString(text(data, "bootID")) &&
		server && text(data, "providerGB") == strconv.Itoa(attachedCapacityGB)
}

// A terminal run may have lost the provider response after creating the disk.
// The original exact intent can admit observation, but cannot repeat the write.
func (c client) attachedCapacityInterruptedOwner(ctx context.Context, run finishedMigrationRun, plan attachedRawDiskPlan) bool {
	if run.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" ||
		!slices.Contains([]string{"failure", "cancelled", "timed_out"}, run.Conclusion) {
		return false
	}
	_, err := c.readAttachedCapacityIntent(ctx, plan)
	return err == nil
}

func (c client) readAttachedCapacityIntent(ctx context.Context, plan attachedRawDiskPlan) (object, error) {
	if plan.Temporary == nil || plan.SizeGB != attachedCapacityGB {
		return nil, errAttachedCapacityAcquisition
	}
	binding := plan.Temporary
	name := attachedCapacityIntentName(binding.Selection)
	intent, err := c.get(ctx, "configmap", "longhorn-system", name, false)
	if err != nil || !recoveredNativeObject(intent, "v1", "ConfigMap", "longhorn-system") ||
		text(intent, "metadata", "name") != name || value(intent, "immutable") != true {
		return nil, errAttachedCapacityAcquisition
	}
	data := valueObject(intent, "data")
	digest, hasDigestPrefix := strings.CutPrefix(text(data, "artifact"), "sha256:")
	matches := len(data) == 9 && hasDigestPrefix && retentionDigest.MatchString(digest) &&
		isolationUID.MatchString(text(data, "activation")) && text(data, "run") == plan.Run &&
		text(data, "source") == plan.Source && text(data, "selection") == binding.Selection &&
		text(data, "nodeUID") == binding.NodeUID && text(data, "providerID") == binding.ProviderID &&
		text(data, "bootID") == binding.BootID && text(data, "providerGB") == strconv.Itoa(attachedCapacityGB)
	if !matches {
		return nil, errAttachedCapacityAcquisition
	}
	return intent, nil
}

func authorizeAttachedCapacityAcquisition(getenv func(string) string) error {
	selection := getenv("LONGHORN_V2_NODE")
	if getenv("LONGHORN_V2_OPERATION") != acquireAttachedV2Capacity || getenv("LONGHORN_V2_DATABASE") != "" ||
		attachedTemporaryPoolRole(selection) != "v1" || getenv("GITHUB_ACTOR") != "devantler" {
		return errAttachedCapacityAcquisition
	}
	return authorizeWorkflow(getenv, acquireAttachedV2Capacity+":"+selection+":"+strconv.Itoa(attachedCapacityGB))
}

func (a temporaryV2Activation) acquireAttachedCapacity(ctx context.Context, transport http.RoundTripper,
	token, selection, digest string) error {
	if token == "" || attachedTemporaryPoolRole(selection) != "v1" || !validBenchmarkOwner(a.owner, a.source) {
		return errAttachedCapacityAcquisition
	}
	release, err := a.c.confirmAttachedV2Release(ctx, digest)
	if err != nil {
		return err
	}
	storage, err := a.observeRecoveryStorage(ctx, nil)
	if err != nil || !attachedCapacitySlotAvailable(storage.Disks, selection) {
		// Exhaust the paid third-domain reserve route before ordering either disk.
		return errAttachedCapacityAcquisition
	}
	binding, found := storage.Targets[selection]
	server, valid := attachedVolumeProviderID(binding.ProviderID)
	if !found || !valid || binding.Selection != selection {
		return errAttachedCapacityAcquisition
	}
	if err := a.confirmAttachedCapacityShortfall(ctx, storage, binding); err != nil {
		return err
	}
	name := attachedCapacityIntentName(selection)
	plan := attachedRawDiskPlan{Run: a.owner, Source: a.source, ServerID: server, SizeGB: attachedCapacityGB, Temporary: &binding}
	if err := verifyAttachedCapacityOffer(ctx, transport, token, name, binding.Name, server); err != nil {
		return err
	}
	intent, err := a.c.get(ctx, "configmap", "longhorn-system", name, true)
	if err != nil || intent != nil {
		return errAttachedCapacityAcquisition
	}
	payload := object{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
		"metadata": object{"name": name, "namespace": "longhorn-system"},
		"data": object{"run": a.owner, "source": a.source, "artifact": digest, "activation": storage.Activation.UID,
			"selection": selection, "nodeUID": binding.NodeUID, "providerID": binding.ProviderID,
			"bootID": binding.BootID, "providerGB": strconv.Itoa(attachedCapacityGB)},
	}
	created, err := a.c.create(ctx, a.source, payload)
	if err != nil {
		return errAttachedCapacityAcquisition
	}
	current, err := a.observeRecoveryStorage(ctx, nil)
	if err != nil || !recoveryJSONEqual(storage, current) {
		return errAttachedCapacityAcquisition
	}
	node, err := a.c.get(ctx, "node", "", binding.Name, false)
	if err != nil || !recoveryAttachedNodeMatches(plan, node) ||
		!ready(valueObject(node, "status")) || value(node, "spec", "unschedulable") == true {
		return errAttachedCapacityAcquisition
	}
	if err := verifyAttachedCapacityOffer(ctx, transport, token, name, binding.Name, server); err != nil {
		return err
	}
	live, err := a.c.get(ctx, "configmap", "longhorn-system", name, false)
	if err != nil || !recoveredNativeObject(live, "v1", "ConfigMap", "longhorn-system") ||
		benchmarkIdentity(live) != benchmarkIdentity(created) || value(live, "immutable") != true ||
		!recoveryJSONEqual(value(live, "data"), value(payload, "data")) {
		return errAttachedCapacityAcquisition
	}
	latest, err := a.c.confirmAttachedV2Release(ctx, digest)
	if err != nil || latest != release || sourceCurrent(ctx, a.c.run, a.source) != nil {
		return errAttachedCapacityAcquisition
	}
	if err := a.confirmAttachedCapacityShortfall(ctx, current, binding); err != nil {
		return err
	}
	// Once the intent exists, this is the only provider write. A timeout,
	// cancellation or uncertain outcome leaves the intent intact for readback.
	plan.VolumeID, err = createAttachedProviderVolume(ctx, transport, token, name, plan)
	if err != nil {
		return err
	}
	if err := waitForAttachedProviderVolume(ctx, transport, token, node, plan); err != nil {
		return err
	}
	current, err = a.observeRecoveryStorage(ctx, nil)
	if err != nil || !recoveryJSONEqual(storage, current) {
		return errAttachedCapacityAcquisition
	}
	latest, err = a.c.confirmAttachedV2Release(ctx, digest)
	if err != nil || latest != release {
		return errAttachedCapacityAcquisition
	}
	return nil
}

// A replica needs one eligible disk on its worker. Recheck that the existing
// primary still cannot support the planned recovery before incurring spend.
func (a temporaryV2Activation) confirmAttachedCapacityShortfall(ctx context.Context,
	qualified cnpgStorageEnvironment, worker temporaryV2Binding) error {
	var primary cnpgRecoveryDiskBinding
	for _, disk := range qualified.Disks {
		if disk.Selection == worker.Selection && disk.DiskName == "" {
			primary = disk
		}
	}
	node, err := a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", worker.Name, false)
	if err != nil || primary.Node != worker.Name || primary.NodeUID != worker.LonghornUID ||
		!attachedCapacityShortfall(node, primary) {
		return errors.New("the temporary worker's need for additional capacity is unverified")
	}
	return nil
}

func attachedCapacityShortfall(node object, primary cnpgRecoveryDiskBinding) bool {
	if !recoveredNativeObject(node, "longhorn.io/v1beta2", "Node", "longhorn-system") ||
		text(node, "metadata", "name") != primary.Node || text(node, "metadata", "uid") != primary.NodeUID ||
		primary.DiskUUID == "" || primary.InstanceManager == "" {
		return false
	}
	spec := valueObject(node, "spec", "disks", "longhorn-v2")
	status := valueObject(node, "status", "diskStatus", "longhorn-v2")
	if !reviewedBlockDisk(spec, valueObject(blockDisksFor(temporaryRawID(primary.Selection)), "longhorn-v2")) ||
		text(status, "diskUUID") != primary.DiskUUID || text(status, "instanceManagerName") != primary.InstanceManager ||
		text(status, "diskPath") != text(spec, "path") || text(status, "diskType") != "block" ||
		text(status, "diskDriver") != "aio" || !ready(status) {
		return false
	}
	maximum, maxOK := nativeObservationUint(status["storageMaximum"])
	available, freeOK := nativeObservationUint(status["storageAvailable"])
	scheduled, scheduledOK := nativeObservationUint(status["storageScheduled"])
	reserve, reserveOK := nativeObservationUint(spec["storageReserved"])
	gib, err := strconv.ParseUint(strings.TrimSuffix(corootClickHouseDataSize, "Gi"), 10, 64)
	if !maxOK || !freeOK || !scheduledOK || !reserveOK || maximum < reserve ||
		maximum > stagingRawDiskGiB*recoveryGiB || available > maximum || err != nil || gib == 0 {
		return false
	}
	limit := longhornLogicalLimit(maximum, reserve)
	request := gib * recoveryGiB
	return scheduled <= limit && (request+2*recoveryGiB > limit-scheduled ||
		available <= maximum/4+request+reserve+2*recoveryGiB)
}

func attachedCapacitySlotAvailable(disks []cnpgRecoveryDiskBinding, selection string) bool {
	if attachedTemporaryPoolRole(selection) != "v1" {
		return false
	}
	hasReserve := false
	for _, disk := range disks {
		if disk.DiskName == temporaryReserveDiskName && disk.Selection == temporaryReserveSelection {
			hasReserve = true
		}
		if disk.DiskName == temporaryAttachedDiskName && disk.Selection == selection {
			return false
		}
	}
	return hasReserve
}

func verifyAttachedCapacityOffer(ctx context.Context, transport http.RoundTripper, token, name, worker string, server int64) error {
	raw, err := attachedCapacityAPI(ctx, transport, token, http.MethodGet, "/servers/"+strconv.FormatInt(server, 10), nil, nil, http.StatusOK)
	if err != nil {
		return err
	}
	var response object
	if strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &response) != nil ||
		value(response, "server", "id") != float64(server) || text(response, "server", "name") != worker ||
		!inventoryTemporaryNode.MatchString(worker) || text(response, "server", "status") != "running" {
		return errAttachedCapacityAcquisition
	}
	raw, err = attachedCapacityAPI(ctx, transport, token, http.MethodGet, "/pricing", nil, nil, http.StatusOK)
	if err != nil {
		return err
	}
	response = nil
	if strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &response) != nil || text(response, "pricing", "currency") != "EUR" {
		return errAttachedCapacityAcquisition
	}
	rate, err := strconv.ParseFloat(text(response, "pricing", "volume", "price_per_gb_month", "net"), 64)
	if err != nil || math.IsNaN(rate) || rate <= 0 || rate > attachedCapacityNetRate {
		return errAttachedCapacityAcquisition
	}
	volumes, err := readAttachedVolumePage(ctx, transport, token, url.Values{})
	if err != nil {
		return err
	}
	for _, row := range volumes {
		assignee, present := row["assignee"]
		if !present || text(row, "name") == "" || text(row, "name") == name {
			return errAttachedCapacityAcquisition
		}
		if assignee == nil {
			if row["server"] != nil {
				return errAttachedCapacityAcquisition
			}
			continue
		}
		id, valid := nativeObservationUint(value(row, "assignee", "id"))
		if text(row, "assignee", "type") != "server" || !valid || id == 0 || id == uint64(server) ||
			(row["server"] != nil && row["server"] != float64(id)) {
			return errAttachedCapacityAcquisition
		}
	}
	return nil
}

func createAttachedProviderVolume(ctx context.Context, transport http.RoundTripper, token, name string, plan attachedRawDiskPlan) (int64, error) {
	if plan.Temporary == nil || attachedTemporaryPoolRole(plan.Temporary.Selection) != "v1" ||
		name != attachedCapacityIntentName(plan.Temporary.Selection) ||
		plan.VolumeID != 0 || plan.ServerID < 1 || plan.ServerID >= 1<<53 || plan.SizeGB != attachedCapacityGB ||
		!validBenchmarkOwner(plan.Run, plan.Source) {
		return 0, errAttachedCapacityAcquisition
	}
	body, err := json.Marshal(object{"name": name, "size": plan.SizeGB, "server": plan.ServerID, "automount": false,
		"labels": object{attachedStorageOwnerLabel: plan.Run, attachedStorageSourceLabel: plan.Source}})
	if err != nil {
		return 0, errAttachedCapacityAcquisition
	}
	raw, err := attachedCapacityAPI(ctx, transport, token, http.MethodPost, "/volumes", nil, body, http.StatusCreated)
	if err != nil {
		return 0, err
	}
	var response object
	if strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &response) != nil {
		return 0, errAttachedCapacityAcquisition
	}
	id, valid := nativeObservationUint(value(response, "volume", "id"))
	if !valid || id == 0 || id >= 1<<53 || text(response, "volume", "name") != name ||
		text(response, "volume", "labels", attachedStorageOwnerLabel) != plan.Run ||
		text(response, "volume", "labels", attachedStorageSourceLabel) != plan.Source ||
		value(response, "volume", "size") != float64(plan.SizeGB) {
		return 0, errAttachedCapacityAcquisition
	}
	return int64(id), nil
}

func waitForAttachedProviderVolume(ctx context.Context, transport http.RoundTripper, token string, node object, plan attachedRawDiskPlan) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for {
		raw, err := readOpenBaoProviderVolume(ctx, transport, token, strconv.FormatInt(plan.VolumeID, 10))
		if err == nil {
			if _, _, err = bindOwnedAttachedProviderVolume(plan, node, raw); err == nil {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errAttachedCapacityAcquisition
		case <-time.After(3 * time.Second):
		}
	}
}

func attachedCapacityAPI(ctx context.Context, transport http.RoundTripper, token, method, path string, query url.Values, body []byte, expected int) ([]byte, error) {
	server, serverPath := strings.CutPrefix(path, "/servers/")
	_, serverID := parseProviderVolumeHandle(server)
	providerRead := method == http.MethodGet && body == nil &&
		((path == "/volumes" && query.Get("page") == "1" && query.Get("per_page") == "50") ||
			(len(query) == 0 && (path == "/pricing" || serverPath && serverID)))
	providerWrite := method == http.MethodPost && path == "/volumes" && len(body) > 0 && len(query) == 0
	if token == "" || !providerRead && !providerWrite {
		return nil, errAttachedCapacityAcquisition
	}
	if transport == nil {
		direct := &http.Transport{DisableCompression: true}
		defer direct.CloseIdleConnections()
		transport = direct
	}
	api := &http.Client{Transport: transport, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var content io.Reader
	if providerWrite {
		content = bytes.NewReader(body)
	}
	endpoint := url.URL{Scheme: "https", Host: "api.hetzner.cloud", Path: "/v1" + path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), content)
	if err != nil {
		return nil, errAttachedCapacityAcquisition
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := api.Do(req)
	if err != nil {
		return nil, errAttachedCapacityAcquisition
	}
	const limit = 1 << 20
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, limit+1))
	closeErr := response.Body.Close()
	if response.StatusCode != expected || readErr != nil || closeErr != nil || len(raw) > limit {
		return nil, errAttachedCapacityAcquisition
	}
	return raw, nil
}
