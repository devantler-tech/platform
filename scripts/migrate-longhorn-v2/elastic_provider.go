package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

func readElasticProviderServers(ctx context.Context, transport http.RoundTripper, token string, nodes []object) ([]object, error) {
	unverified := errors.New("the elastic worker roster could not be verified against Hetzner")
	if token == "" || len(nodes) == 0 {
		return nil, unverified
	}
	type serverIdentity struct {
		name string
		id   int64
	}
	roster := make([]serverIdentity, 0, len(nodes))
	ids, names := make(map[int64]bool), make(map[string]bool)
	for _, node := range nodes {
		name := text(node, "metadata", "name")
		provider := text(node, "spec", "providerID")
		id, err := strconv.ParseInt(strings.TrimPrefix(provider, "hcloud://"), 10, 64)
		if err != nil || id < 1 || id >= 1<<53 || !providerStatsHost.MatchString(provider) ||
			!kubeName.MatchString(name) || ids[id] || names[name] {
			return nil, unverified
		}
		ids[id], names[name] = true, true
		roster = append(roster, serverIdentity{name, id})
	}
	if transport == nil {
		direct := &http.Transport{DisableCompression: true}
		defer direct.CloseIdleConnections()
		transport = direct
	}
	api := &http.Client{Transport: transport, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	servers := make([]object, 0, len(roster))
	for _, identity := range roster {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			"https://api.hetzner.cloud/v1/servers/"+strconv.FormatInt(identity.id, 10), nil)
		if err != nil {
			return nil, unverified
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := api.Do(req)
		if err != nil {
			return nil, unverified
		}
		raw, readErr := io.ReadAll(io.LimitReader(res.Body, benchmarkProviderReplyLimit+1))
		closeErr := res.Body.Close()
		if res.StatusCode != http.StatusOK || readErr != nil || closeErr != nil ||
			len(raw) > benchmarkProviderReplyLimit || strictjson.Validate(raw, map[string][]string{
			"":                   {"server"},
			"server":             {"id", "name", "status", "labels", "server_type", "protection", "volumes"},
			"server.labels":      {"hcloud/node-group"},
			"server.server_type": {"name"},
			"server.protection":  {"delete", "rebuild"},
		}) != nil {
			return nil, unverified
		}
		var native struct{ Server object }
		if json.Unmarshal(raw, &native) != nil || value(native.Server, "id") != float64(identity.id) ||
			text(native.Server, "name") != identity.name || text(native.Server, "status") != "running" {
			return nil, unverified
		}
		servers = append(servers, native.Server)
	}
	return servers, nil
}
