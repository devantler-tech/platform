package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/maildrift"
)

type driftPodBinding struct {
	uid, containerID, imageID, startedAt string
	stagedWriterExpiry                   time.Time
}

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
			current.Image != image || strings.TrimPrefix(status.ImageID, "docker-pullable://") != image ||
			!reflect.DeepEqual(current.Command, []string{"/usr/local/bin/stalwart"}) ||
			!reflect.DeepEqual(current.Args, []string{"--config", "/etc/stalwart/config.json"}) ||
			len(current.Env) != 1 || len(current.EnvFrom) != 0 || strictJSON(current.Env[0], &publicURL) != nil ||
			publicURL.Name != "STALWART_PUBLIC_URL" || publicURL.Value != "https://stalwart.platform.devantler.tech" {
			return driftPodBinding{}, bad
		}
		return driftPodBinding{observed.Metadata.UID, status.ContainerID, status.ImageID,
			status.State.Running.StartedAt, stagedDriftWriterExpiry(observed.pod)}, nil
	}
	return driftPodBinding{}, bad
}

func hasStagedDriftWriter(p pod) bool {
	if p.Spec.HostNetwork {
		return false
	}
	foundVolume := false
	for _, raw := range p.Spec.Volumes {
		var identity struct{ Name string }
		if json.Unmarshal(raw, &identity) != nil {
			return false
		}
		if identity.Name != maildrift.WriterVolume {
			continue
		}
		var volume struct {
			Name     string
			EmptyDir *struct{ Medium, SizeLimit string }
		}
		if foundVolume || strictJSON(raw, &volume) != nil || volume.EmptyDir == nil || volume.EmptyDir.Medium != "Memory" {
			return false
		}
		foundVolume = true
	}
	foundMount := false
	for _, current := range p.Spec.Containers {
		for _, raw := range current.VolumeMounts {
			var mount struct{ Name, MountPath string }
			if json.Unmarshal(raw, &mount) != nil {
				return false
			}
			if mount.Name != maildrift.WriterVolume && mount.MountPath != maildrift.WriterDir {
				continue
			}
			var expected struct {
				Name, MountPath string
				ReadOnly        bool
			}
			if foundMount || current.Name != "private-mail" ||
				strictJSON(raw, &expected) != nil || !expected.ReadOnly ||
				expected.Name != maildrift.WriterVolume || expected.MountPath != maildrift.WriterDir {
				return false
			}
			foundMount = true
		}
	}
	return foundVolume && foundMount
}

// Bootstrap verifies the key's server-side expiry against this immutable Pod
// setting before writing the authorization file into the memory volume.
func stagedDriftWriterExpiry(p pod) time.Time {
	if !hasStagedDriftWriter(p) {
		return time.Time{}
	}
	var expiry time.Time
	for _, init := range p.Spec.InitContainers {
		if init.Name != "configure" {
			continue
		}
		for _, raw := range init.Env {
			var setting struct{ Name, Value string }
			if json.Unmarshal(raw, &setting) != nil {
				return time.Time{}
			}
			if setting.Name != maildrift.WriterUntilEnv {
				continue
			}
			if !expiry.IsZero() || strictJSON(raw, &setting) != nil {
				return time.Time{}
			}
			parsed, err := time.Parse(time.RFC3339, setting.Value)
			if err != nil || parsed.IsZero() || parsed.UTC().Format(time.RFC3339) != setting.Value {
				return time.Time{}
			}
			expiry = parsed
		}
	}
	return expiry
}

type driftJMAP struct {
	run           executor
	send          inputExecutor
	image         string
	binding       driftPodBinding
	authorization []byte
	clientID      string
	expiresAt     time.Time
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
	args := []string{"--context", "admin@prod", "--request-timeout=10s", "exec",
		"-i", "-n", "private-mail", "private-mail-0", "-c", "private-mail", "--", "/usr/bin/curl", "--disable"}
	if len(client.authorization) == 0 {
		if current.stagedWriterExpiry.IsZero() {
			return nil, bad
		}
		args = append(args, "--config", maildrift.WriterConfig)
	} else {
		_, _ = fmt.Fprintf(&input, "header = \"Authorization: Bearer %s\"\n", client.authorization)
	}
	_, _ = fmt.Fprintf(&input, "data = %s\n", strconv.Quote(string(body)))
	defer clear(input.Bytes())
	args = append(args,
		"--config", "-", "--noproxy", "*", "--proto", "=http", "--silent", "--fail", "--connect-timeout", "2",
		"--max-time", "5", "--max-filesize", "65536", "--header", "Content-Type: application/json", "http://127.0.0.1:8080/jmap")
	raw, err := client.send(ctx, input.Bytes(), args...)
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

const driftRegistrationDescription = "Disposable scheduled mail drift exercise"

func (client driftJMAP) load(ctx context.Context) (string, error) {
	if !maildrift.IsExerciseClient(client.clientID) {
		return "", errors.New("invalid disposable registration")
	}
	properties := []string{"id", "clientId", "description", "redirectUris", "postLogoutRedirectUris", "scopes", "grantTypes", "expiresAt", "secret"}
	response, err := client.request(ctx, [][]any{
		{"x:OAuthClient/query", map[string]any{
			"filter":         map[string]string{"clientId": client.clientID},
			"calculateTotal": true,
			"limit":          2,
		}, "ids"},
		{"x:OAuthClient/get", map[string]any{
			"#ids":       map[string]string{"resultOf": "ids", "name": "x:OAuthClient/query", "path": "/ids"},
			"properties": properties,
		}, "clients"},
	})
	if err != nil {
		return "", err
	}
	return client.decodeRegistration(response[0][1], response[1][1])
}

func (client driftJMAP) decodeRegistration(query, get json.RawMessage) (string, error) {
	bad := errors.New("disposable registration could not be verified")
	var ids struct {
		Total *int
		IDs   []string
	}
	var clients struct {
		List []struct {
			ID, ClientID, Description, Secret                        string
			RedirectUris, PostLogoutRedirectUris, Scopes, GrantTypes map[string]bool
			ExpiresAt                                                time.Time
		}
		NotFound []string
	}
	if json.Unmarshal(query, &ids) != nil || json.Unmarshal(get, &clients) != nil ||
		ids.Total == nil || *ids.Total > 1 || ids.IDs == nil || clients.List == nil ||
		*ids.Total != len(ids.IDs) || *ids.Total != len(clients.List) || len(clients.NotFound) != 0 {
		return "", bad
	}
	if *ids.Total == 0 {
		return "", nil
	}
	id, setting := ids.IDs[0], clients.List[0]
	if id == "" || len(id) > 256 || setting.ID != id || setting.ClientID != client.clientID ||
		setting.Description != driftRegistrationDescription || setting.Secret != "" ||
		len(setting.RedirectUris) != 0 || len(setting.PostLogoutRedirectUris) != 0 ||
		len(setting.Scopes) != 0 || len(setting.GrantTypes) != 0 || !setting.ExpiresAt.Equal(client.expiresAt) {
		return "", bad
	}
	return id, nil
}

func (client driftJMAP) create(ctx context.Context) (string, error) {
	if !maildrift.IsExerciseClient(client.clientID) || client.expiresAt.IsZero() {
		return "", errors.New("invalid disposable registration")
	}
	registration := map[string]any{
		"clientId": client.clientID, "description": driftRegistrationDescription, "expiresAt": client.expiresAt,
		"redirectUris": map[string]bool{}, "postLogoutRedirectUris": map[string]bool{},
		"scopes": map[string]bool{}, "grantTypes": map[string]bool{}, "secret": nil,
	}
	response, err := client.request(ctx, [][]any{
		{"x:OAuthClient/set", map[string]any{"create": map[string]any{"exercise": registration}}, "create"},
	})
	var result struct {
		Created map[string]struct{ ID string }
	}
	if err != nil || json.Unmarshal(response[0][1], &result) != nil ||
		len(result.Created) != 1 || result.Created["exercise"].ID == "" {
		return "", errors.New("disposable registration creation response could not be verified")
	}
	return result.Created["exercise"].ID, nil
}

func (client driftJMAP) remove(ctx context.Context, id string) error {
	response, err := client.request(ctx, [][]any{
		{"x:OAuthClient/set", map[string]any{"destroy": []string{id}}, "remove"},
	})
	var result struct{ Destroyed []string }
	if err != nil || json.Unmarshal(response[0][1], &result) != nil ||
		len(result.Destroyed) != 1 || result.Destroyed[0] != id {
		return errors.New("disposable registration removal response could not be verified")
	}
	return nil
}
