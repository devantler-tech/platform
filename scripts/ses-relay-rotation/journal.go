package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const (
	baoLoginEndpoint = "/v1/auth/kubernetes/login"
	// This endpoint must remain separate from the record that serving mail reads.
	candidateEndpoint = "/v1/secret/data/infrastructure/email/ses-smtp-candidate"
	baoResponseLimit  = 64 * 1024
)

type baoJournal struct {
	client *http.Client
	base   *url.URL
	token  string
}

func openJournal(ctx context.Context, client *http.Client, address, role, tokenFile string) (*baoJournal, error) {
	base, err := url.Parse(address)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil ||
		(strings.TrimSuffix(base.Path, "/") != "") || base.RawQuery != "" || base.Fragment != "" ||
		role == "" || tokenFile == "" {
		return nil, errors.New("relay staging requires a secure OpenBao address, role and projected token")
	}
	raw, err := os.ReadFile(tokenFile)
	token := strings.TrimSpace(string(raw))
	if err != nil || token == "" {
		return nil, errors.New("relay staging could not read the OpenBao workload token")
	}
	journal := &baoJournal{client: client, base: base}
	payload := map[string]string{"role": role, "jwt": token}
	var response struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	status, err := journal.request(ctx, http.MethodPost, baoLoginEndpoint, payload, &response)
	if err != nil || status != http.StatusOK || response.Auth.ClientToken == "" {
		return nil, errors.New("relay staging could not authenticate to OpenBao")
	}
	journal.token = response.Auth.ClientToken
	return journal, nil
}

func (j *baoJournal) read(ctx context.Context) (relayCandidate, uint64, error) {
	var response struct {
		Data struct {
			Candidate relayCandidate `json:"data"`
			Metadata  struct {
				Version uint64 `json:"version"`
			} `json:"metadata"`
		} `json:"data"`
	}
	status, err := j.request(ctx, http.MethodGet, candidateEndpoint, nil, &response)
	if status == http.StatusNotFound && err == nil {
		return relayCandidate{}, 0, nil
	}
	if err != nil || status != http.StatusOK || response.Data.Metadata.Version == 0 {
		return relayCandidate{}, 0, errors.New("relay staging could not read the OpenBao candidate")
	}
	return response.Data.Candidate, response.Data.Metadata.Version, nil
}

func (j *baoJournal) write(ctx context.Context, version uint64, candidate relayCandidate) (uint64, error) {
	payload := struct {
		Options map[string]uint64 `json:"options"`
		Data    relayCandidate    `json:"data"`
	}{Options: map[string]uint64{"cas": version}, Data: candidate}
	var response struct {
		Data struct {
			Version uint64 `json:"version"`
		} `json:"data"`
	}
	status, err := j.request(ctx, http.MethodPost, candidateEndpoint, payload, &response)
	if err != nil || status != http.StatusOK || response.Data.Version != version+1 {
		return 0, errors.New("relay staging could not confirm the compare-and-set write to OpenBao")
	}
	return response.Data.Version, nil
}

func (j *baoJournal) request(ctx context.Context, method, endpoint string, payload, output any) (int, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, j.base.JoinPath(endpoint).String(), body)
	if err != nil {
		return 0, err
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if j.token != "" {
		request.Header.Set("X-Vault-Token", j.token)
	}
	response, err := j.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return response.StatusCode, nil
	}
	err = json.NewDecoder(io.LimitReader(response.Body, baoResponseLimit)).Decode(output)
	return response.StatusCode, err
}
