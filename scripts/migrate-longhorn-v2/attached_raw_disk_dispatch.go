package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const observeAttachedV2Capacity = "observe-attached-v2-capacity"
const attachedV2SourceKind = "ocirepositories.source.toolkit.fluxcd.io"

func authorizeAttachedV2Capacity(getenv func(string) string) (attachedRawDiskPlan, error) {
	var zero attachedRawDiskPlan
	selection := getenv("LONGHORN_V2_NODE")
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(confirmation, ":")
	if getenv("LONGHORN_V2_OPERATION") != observeAttachedV2Capacity ||
		getenv("LONGHORN_V2_DATABASE") != "" || attachedTemporaryPoolRole(selection) != "v1" ||
		len(fields) != 5 || fields[0] != observeAttachedV2Capacity || fields[1] != selection ||
		!validBenchmarkOwner(fields[2], fields[3]) || fields[2] == getenv("GITHUB_RUN_ID") {
		return zero, errAttachedRawDisk
	}
	size, valid := parseProviderVolumeHandle(fields[4])
	if !valid || size < 10 || size > 10000 {
		return zero, errAttachedRawDisk
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return zero, err
	}
	return attachedRawDiskPlan{Run: fields[2], Source: fields[3], SizeGB: size}, nil
}

func attachedV2CapacityReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil || !attachedV2CapacityReadAllowed(program, args) {
		return nil, errors.New("attached capacity observation permits only scoped reads")
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func attachedV2CapacityReadAllowed(program string, args []string) bool {
	if temporaryReserveReadAllowed(program, args) {
		return true
	}
	if program != "kubectl" || len(args) < 4 ||
		!slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) {
		return false
	}
	if slices.Equal(args[3:], []string{"--raw=/api/v1/persistentvolumes"}) {
		return true
	}
	if slices.Equal(args[3:], []string{attachedV2SourceKind, "flux-system", "--output=json", "--namespace=flux-system"}) {
		return true
	}
	return len(args) >= 7 && args[3] == "configmap" && args[4] == temporaryReserveJournal &&
		(slices.Equal(args[5:], []string{"--output=json", "--namespace=longhorn-system"}) ||
			slices.Equal(args[5:], []string{"--output=json", "--namespace=longhorn-system", "--ignore-not-found"}))
}

func (c client) confirmAttachedV2Release(ctx context.Context, digest string) (benchmarkResource, error) {
	var zero benchmarkResource
	hash, valid := strings.CutPrefix(digest, "sha256:")
	if !valid || !retentionDigest.MatchString(hash) {
		return zero, errAttachedRawDisk
	}
	found, err := c.get(ctx, attachedV2SourceKind, "flux-system", "flux-system", false)
	if err != nil || !recoveredNativeObject(found, "source.toolkit.fluxcd.io/v1", "OCIRepository", "flux-system") ||
		text(found, "metadata", "name") != "flux-system" || text(found, "spec", "verify", "provider") != "cosign" ||
		text(found, "status", "artifact", "revision") != "latest@"+digest ||
		!conditionsTrue(valueObject(found, "status"), "Ready", "SourceVerified") {
		return zero, errAttachedRawDisk
	}
	generation, known := nativeObservationUint(value(found, "metadata", "generation"))
	observed, observedKnown := nativeObservationUint(value(found, "status", "observedGeneration"))
	if !known || !observedKnown || generation == 0 || generation != observed {
		return zero, errAttachedRawDisk
	}
	return benchmarkIdentity(found), nil
}

func attachedVolumeProviderID(raw string) (int64, bool) {
	value, ok := strings.CutPrefix(raw, "hcloud://")
	if !ok {
		return 0, false
	}
	return parseProviderVolumeHandle(value)
}

// Find the exact owned volume without passing or printing a provider handle in
// workflow inputs. A wider or ambiguous census cannot choose a device.
func readOwnedAttachedVolume(ctx context.Context, transport http.RoundTripper, token string, plan attachedRawDiskPlan) (int64, error) {
	if token == "" || !validBenchmarkOwner(plan.Run, plan.Source) || plan.ServerID < 1 || plan.SizeGB < 10 || plan.SizeGB > 10000 {
		return 0, errAttachedRawDisk
	}
	if transport == nil {
		direct := &http.Transport{DisableCompression: true}
		defer direct.CloseIdleConnections()
		transport = direct
	}
	api := &http.Client{Transport: transport, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	query := url.Values{
		"page": {"1"}, "per_page": {"50"},
		"label_selector": {attachedStorageOwnerLabel + "=" + plan.Run + "," + attachedStorageSourceLabel + "=" + plan.Source},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.hetzner.cloud/v1/volumes?"+query.Encode(), nil)
	if err != nil {
		return 0, errAttachedRawDisk
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := api.Do(request)
	if err != nil {
		return 0, errAttachedRawDisk
	}
	const limit = 1 << 20
	data, readErr := io.ReadAll(io.LimitReader(response.Body, limit+1))
	closeErr := response.Body.Close()
	if response.StatusCode != http.StatusOK || readErr != nil || closeErr != nil || len(data) > limit {
		return 0, errAttachedRawDisk
	}
	return matchOwnedAttachedVolume(data, plan)
}

func matchOwnedAttachedVolume(data []byte, plan attachedRawDiskPlan) (int64, error) {
	var snapshot struct {
		Volumes []object `json:"volumes"`
		Meta    struct {
			Pagination struct {
				Page     int             `json:"page"`
				PerPage  int             `json:"per_page"`
				Next     json.RawMessage `json:"next_page"`
				Previous json.RawMessage `json:"previous_page"`
				Last     int             `json:"last_page"`
				Total    *int            `json:"total_entries"`
			} `json:"pagination"`
		} `json:"meta"`
	}
	if strictjson.Validate(data, map[string][]string{
		"": {"volumes", "meta"}, "meta.pagination": {"page", "per_page", "next_page", "previous_page", "last_page", "total_entries"},
	}) != nil || json.Unmarshal(data, &snapshot) != nil {
		return 0, errAttachedRawDisk
	}
	page := snapshot.Meta.Pagination
	if page.Page != 1 || page.PerPage != 50 || page.Last != 1 ||
		!bytes.Equal(bytes.TrimSpace(page.Previous), []byte("null")) ||
		!bytes.Equal(bytes.TrimSpace(page.Next), []byte("null")) ||
		page.Total == nil || *page.Total != len(snapshot.Volumes) || len(snapshot.Volumes) > 50 {
		return 0, errAttachedRawDisk
	}
	var selected int64
	seen := map[uint64]bool{}
	for _, row := range snapshot.Volumes {
		id, known := nativeObservationUint(row["id"])
		if !known || id == 0 || id >= 1<<53 || seen[id] ||
			text(row, "labels", attachedStorageOwnerLabel) != plan.Run ||
			text(row, "labels", attachedStorageSourceLabel) != plan.Source {
			return 0, errAttachedRawDisk
		}
		seen[id] = true
		if value(row, "assignee", "id") != float64(plan.ServerID) || text(row, "assignee", "type") != "server" {
			continue
		}
		if selected != 0 || row["size"] != float64(plan.SizeGB) {
			return 0, errAttachedRawDisk
		}
		selected = int64(id)
	}
	if selected == 0 {
		return 0, errAttachedRawDisk
	}
	return selected, nil
}
