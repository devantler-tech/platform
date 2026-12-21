package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

const (
	openBaoRole  = "fleetdm-valkey-rotator"
	loginPath    = "/v1/auth/kubernetes/login"
	cacheKVPath  = "/v1/secret/data/apps/fleetdm/redis"
	mysqlBaoRole = "fleetdm-mysql-rotator"
	mysqlKVPath  = "/v1/secret/data/apps/fleetdm/mysql-client"
)

type openBaoStore struct {
	client   *http.Client
	endpoint *url.URL
	token    string
	kvPath   string
}

func openBaoLogin(ctx context.Context, client *http.Client, address, jwt, role, kvPath string) (*openBaoStore, error) {
	endpoint, err := url.Parse(address)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.Path != "" || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return nil, errors.New("invalid OpenBao service URL")
	}
	if jwt == "" {
		return nil, errors.New("missing OpenBao workload identity token")
	}
	store := &openBaoStore{client: client, endpoint: endpoint, kvPath: kvPath}
	var response struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := store.request(ctx, http.MethodPost, loginPath, map[string]string{"role": role, "jwt": jwt}, &response); err != nil {
		return nil, fmt.Errorf("authenticate OpenBao workload: %w", err)
	}
	if response.Auth.ClientToken == "" {
		return nil, errors.New("missing workload session in OpenBao login response")
	}
	store.token = response.Auth.ClientToken
	return store, nil
}

func (s *openBaoStore) read(ctx context.Context) (credentialRevision, error) {
	var response struct {
		Data struct {
			Values   map[string]*string `json:"data"`
			Metadata struct {
				Version      int    `json:"version"`
				DeletionTime string `json:"deletion_time"`
				Destroyed    bool   `json:"destroyed"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if err := s.request(ctx, http.MethodGet, s.kvPath, nil, &response); err != nil {
		return credentialRevision{}, fmt.Errorf("read current Fleet credential: %w", err)
	}
	if response.Data.Metadata.Version <= 0 || response.Data.Metadata.Destroyed || response.Data.Metadata.DeletionTime != "" || response.Data.Values == nil {
		return credentialRevision{}, errors.New("current Fleet credential does not have a live KV version")
	}
	values := make(map[string]string, len(response.Data.Values))
	for key, value := range response.Data.Values {
		if value == nil {
			return credentialRevision{}, errors.New("current Fleet credential contains a non-string value")
		}
		values[key] = *value
	}
	return credentialRevision{version: response.Data.Metadata.Version, values: values}, nil
}

func (s *openBaoStore) compareAndSet(ctx context.Context, revision credentialRevision) error {
	if revision.version <= 0 {
		return errors.New("cannot update Fleet credentials without an existing KV version")
	}
	request := struct {
		Options map[string]int    `json:"options"`
		Values  map[string]string `json:"data"`
	}{Options: map[string]int{"cas": revision.version}, Values: revision.values}
	var response struct {
		Data struct {
			Version int `json:"version"`
		} `json:"data"`
	}
	if err := s.request(ctx, http.MethodPost, s.kvPath, request, &response); err != nil {
		return fmt.Errorf("write Fleet credential with version check: %w", err)
	}
	if response.Data.Version != revision.version+1 {
		return errors.New("unconfirmed Fleet credential version in OpenBao response")
	}
	return nil
}

func (s *openBaoStore) request(ctx context.Context, method, path string, body, response any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return errors.New("could not encode OpenBao request")
		}
		reader = bytes.NewReader(data)
	}
	endpoint := s.endpoint.ResolveReference(&url.URL{Path: path})
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), reader)
	if err != nil {
		return errors.New("could not construct OpenBao request")
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if s.token != "" {
		request.Header.Set("X-Vault-Token", s.token)
	}
	res, err := s.client.Do(request)
	if err != nil {
		return errors.New("could not complete OpenBao request")
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected HTTP %d from OpenBao", res.StatusCode)
	}
	const maxResponse = 64 * 1024
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse || json.Unmarshal(data, response) != nil {
		return errors.New("incomplete or invalid OpenBao response")
	}
	return nil
}
