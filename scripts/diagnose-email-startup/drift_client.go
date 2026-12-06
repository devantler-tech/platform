package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
)

type driftPodBinding struct{ uid, containerID, imageID, startedAt string }

func readDriftPod(ctx context.Context, run executor, image string) (driftPodBinding, error) {
	raw, err := request(ctx, run, "get", "pod", "private-mail-0", "-n", "private-mail", "-o", "json")
	bad := errors.New("serving mail container cannot be bound")
	var observed struct {
		pod
		Metadata struct {
			metadata
			OwnerReferences []driftOwner
		}
	}
	if err != nil || uniqueJSON(raw) != nil || json.Unmarshal(raw, &observed) != nil ||
		observed.Metadata.Name != "private-mail-0" || observed.Metadata.Namespace != "private-mail" ||
		!uuidPattern.MatchString(observed.Metadata.UID) || observed.Spec.ShareProcessNamespace ||
		len(observed.Metadata.OwnerReferences) != 1 {
		return driftPodBinding{}, bad
	}
	owner := observed.Metadata.OwnerReferences[0]
	if owner.APIVersion != "apps/v1" || owner.Kind != "StatefulSet" || owner.Name != "private-mail" ||
		!owner.Controller || !uuidPattern.MatchString(owner.UID) {
		return driftPodBinding{}, bad
	}
	for _, current := range observed.Spec.Containers {
		if current.Name != "private-mail" {
			continue
		}
		status, ok := statusFor(observed.pod, "private-mail")
		var publicURL struct{ Name, Value string }
		if !ok || !status.Ready || status.State.Running == nil || status.ContainerID == "" || status.ImageID == "" ||
			current.Image != image || !reflect.DeepEqual(current.Command, []string{"/usr/local/bin/stalwart"}) ||
			!reflect.DeepEqual(current.Args, []string{"--config", "/etc/stalwart/config.json"}) ||
			len(current.Env) != 1 || len(current.EnvFrom) != 0 || strictJSON(current.Env[0], &publicURL) != nil ||
			publicURL.Name != "STALWART_PUBLIC_URL" || publicURL.Value != "https://stalwart.platform.devantler.tech" {
			return driftPodBinding{}, bad
		}
		return driftPodBinding{observed.Metadata.UID, status.ContainerID, status.ImageID, status.State.Running.StartedAt}, nil
	}
	return driftPodBinding{}, bad
}

type driftJMAP struct {
	run           executor
	send          inputExecutor
	image         string
	binding       driftPodBinding
	authorization []byte
}

func (client driftJMAP) request(ctx context.Context, calls [][]any) ([][]json.RawMessage, error) {
	bad := errors.New("mail administration response could not be verified")
	current, err := readDriftPod(ctx, client.run, client.image)
	if err != nil || current != client.binding {
		return nil, bad
	}
	body, err := json.Marshal(map[string]any{
		"using":       []string{"urn:ietf:params:jmap:core", "urn:stalwart:jmap"},
		"methodCalls": calls,
	})
	if err != nil {
		return nil, bad
	}
	var input bytes.Buffer
	_, _ = fmt.Fprintf(&input, "header = \"Authorization: Bearer %s\"\ndata = %s\n", client.authorization, strconv.Quote(string(body)))
	defer clear(input.Bytes())
	raw, err := client.send(ctx, input.Bytes(), "--context", "admin@prod", "--request-timeout=10s", "exec",
		"-i", "-n", "private-mail", "private-mail-0", "-c", "private-mail", "--", "/usr/bin/curl", "--disable",
		"--config", "-", "--noproxy", "*", "--proto", "=http", "--silent", "--fail", "--connect-timeout", "2",
		"--max-time", "5", "--max-filesize", "65536", "--header", "Content-Type: application/json", "http://127.0.0.1:8080/jmap")
	defer clear(raw)
	var response struct{ MethodResponses [][]json.RawMessage }
	if err != nil || uniqueJSON(raw) != nil || json.Unmarshal(raw, &response) != nil || len(response.MethodResponses) != len(calls) {
		return nil, bad
	}
	for i, method := range response.MethodResponses {
		var name, tag string
		if len(method) != 3 || json.Unmarshal(method[0], &name) != nil || json.Unmarshal(method[2], &tag) != nil ||
			name != calls[i][0] || tag != calls[i][2] {
			return nil, bad
		}
	}
	return response.MethodResponses, nil
}

func (client driftJMAP) load(ctx context.Context) (driftClient, error) {
	properties := []string{"id", "clientId", "description", "redirectUris", "postLogoutRedirectUris", "scopes", "grantTypes", "expiresAt"}
	response, err := client.request(ctx, [][]any{
		{"x:OAuthClient/query", map[string]any{"calculateTotal": true, "limit": 33}, "ids"},
		{"x:OAuthClient/get", map[string]any{
			"#ids":       map[string]string{"resultOf": "ids", "name": "x:OAuthClient/query", "path": "/ids"},
			"properties": properties,
		}, "clients"},
	})
	if err != nil {
		return driftClient{}, err
	}
	return decodeDriftClient(response[0][1], response[1][1])
}

func decodeDriftClient(query, get json.RawMessage) (driftClient, error) {
	bad := errors.New("webmail client was not uniquely identified")
	var ids struct {
		Total int
		IDs   []string
	}
	var clients struct{ List []map[string]any }
	if json.Unmarshal(query, &ids) != nil || json.Unmarshal(get, &clients) != nil ||
		ids.Total < 1 || ids.Total > 32 || ids.Total != len(ids.IDs) || ids.Total != len(clients.List) {
		return driftClient{}, bad
	}
	requested := make(map[string]bool, len(ids.IDs))
	for _, id := range ids.IDs {
		if id == "" || len(id) > 256 || requested[id] {
			return driftClient{}, bad
		}
		requested[id] = true
	}
	var target driftClient
	for _, setting := range clients.List {
		id, _ := setting["id"].(string)
		if !requested[id] {
			return driftClient{}, bad
		}
		delete(requested, id)
		if setting["clientId"] != "bulwark" {
			continue
		}
		description, ok := setting["description"].(string)
		if !ok || target.id != "" {
			return driftClient{}, bad
		}
		delete(setting, "description")
		otherFields, err := json.Marshal(setting)
		if err != nil {
			return driftClient{}, bad
		}
		target = driftClient{id, description, hashBytes(otherFields)}
	}
	if target.id == "" || len(requested) != 0 {
		return driftClient{}, bad
	}
	return target, nil
}

func (client driftJMAP) setDescription(ctx context.Context, id, description string) error {
	response, err := client.request(ctx, [][]any{
		{"x:OAuthClient/set", map[string]any{"update": map[string]any{id: map[string]string{"description": description}}}, "description"},
	})
	var result struct{ Updated map[string]json.RawMessage }
	if err != nil || json.Unmarshal(response[0][1], &result) != nil {
		return errors.New("webmail description response could not be verified")
	}
	if _, updated := result.Updated[id]; !updated || len(result.Updated) != 1 {
		return errors.New("webmail description update was not acknowledged")
	}
	return nil
}
