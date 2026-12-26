package main

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strings"

	"github.com/devantler-tech/platform/internal/maildrift"
)

//go:embed inventory-request.json
var inventoryRequest []byte

type operation struct {
	Type   string         `json:"@type"`
	Object string         `json:"object"`
	ID     string         `json:"id"`
	Value  map[string]any `json:"value"`
}

func planOperations(plan []byte) ([]operation, error) {
	var ops []operation
	s := bufio.NewScanner(bytes.NewReader(plan))
	for s.Scan() {
		var op operation
		if json.Unmarshal(s.Bytes(), &op) != nil {
			return nil, errConfiguration
		}
		ops = append(ops, op)
	}
	if s.Err() != nil || len(ops) == 0 {
		return nil, errConfiguration
	}
	return ops, nil
}

func validateApply(plan, output []byte) error {
	ops, err := planOperations(plan)
	if err != nil {
		return err
	}
	seen := make(map[int]bool)
	summary := false
	d := json.NewDecoder(bytes.NewReader(output))
	for {
		var receipt struct {
			Index              *int `json:"index"`
			Op, Object, Status string
			Done               *struct {
				Failed *int `json:"failed"`
			} `json:"done"`
		}
		err = d.Decode(&receipt)
		if err == io.EOF {
			break
		}
		if err != nil || summary {
			return errConfiguration
		}
		if receipt.Op == "summary" {
			if receipt.Done == nil || receipt.Done.Failed == nil || *receipt.Done.Failed != 0 {
				return errConfiguration
			}
			summary = true
			continue
		}
		if receipt.Index == nil {
			return errConfiguration
		}
		i := *receipt.Index
		if i < 0 || i >= len(ops) || seen[i] || receipt.Status != "ok" || receipt.Op != ops[i].Type || receipt.Object != ops[i].Object {
			return errConfiguration
		}
		seen[i] = true
	}
	if !summary || len(seen) != len(ops) {
		return errConfiguration
	}
	return nil
}

// Structs may contain native defaults. Security maps are replacements, so an
// extra permission, socket or expression branch must never compare equal.
func policyMatches(want, actual any, key string) bool {
	if key == "aliases" {
		return receivingAliasesMatch(want, actual)
	}
	switch key {
	// A listener's PROXY trust is compared exactly: an expected empty trust
	// must not accept a trust that an earlier plan left in place. So are the
	// advertised services, and the MTA-STS hosts: a stored POP3 entry or a host that
	// is not declared must not survive.
	// The address lists are empty, and an empty list must not match one with sources.
	case "asnUrls", "geoUrls", "match", "enabledPermissions", "disabledPermissions", "bind", "urlPrefix", "events", "roleIds", "defaultUserRoleIds", "defaultAdminRoleIds", "redirectUris", "postLogoutRedirectUris", "scopes", "grantTypes", "requireScopes", "key", "overrideProxyTrustedNetworks", "services", "mxHosts", "acceptedAudiences", "oauthScopes":
		return reflect.DeepEqual(want, actual)
	}
	if wm, ok := want.(map[string]any); ok {
		am, ok := actual.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range wm {
			av, found := am[k]
			if !found || !policyMatches(v, av, k) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(want, actual)
}

type management struct {
	client                    *http.Client
	checkExerciseRegistration bool
	// user defaults to the recovery administrator the bootstrap starts.
	url, user, password, apiKey string
}

// managementRequestError carries only a fixed diagnostic or an HTTP status.
// The response body, endpoint and underlying transport error stay private.
type managementRequestError string

func (e managementRequestError) Error() string { return string(e) }
func (e managementRequestError) Unwrap() error { return errConfiguration }

func (m management) request(ctx context.Context, path string, body []byte) ([]byte, error) {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := m.authenticatedRequest(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := m.client.Do(req)
	if err != nil {
		return nil, managementRequestError("request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, managementRequestError(fmt.Sprintf("HTTP %d", response.StatusCode))
	}
	b, err := io.ReadAll(io.LimitReader(response.Body, 262145))
	if err != nil || len(b) > 262144 {
		return nil, managementRequestError("invalid response body")
	}
	return b, nil
}

func (m management) authenticatedRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, m.url+path, body)
	if err != nil {
		return nil, errConfiguration
	}
	if m.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+m.apiKey)
	} else {
		user := m.user
		if user == "" {
			user = "bootstrap"
		}
		req.SetBasicAuth(user, m.password)
	}
	return req, nil
}

func (m management) call(ctx context.Context, object, method string, args any) (map[string]any, error) {
	return m.callJMAP(ctx, "x:"+object+"/"+method, "urn:stalwart:jmap", args)
}

func (m management) callJMAP(ctx context.Context, name, capability string, args any) (map[string]any, error) {
	b, err := json.Marshal(map[string]any{"using": []string{"urn:ietf:params:jmap:core", capability}, "methodCalls": []any{[]any{name, args, "verify"}}})
	if err != nil {
		return nil, errConfiguration
	}
	b, err = m.request(ctx, "/jmap", b)
	if err != nil {
		return nil, err
	}
	var response struct {
		Methods [][]json.RawMessage `json:"methodResponses"`
	}
	var returned, tag string
	var result map[string]any
	if json.Unmarshal(b, &response) != nil || len(response.Methods) != 1 || len(response.Methods[0]) != 3 || json.Unmarshal(response.Methods[0][0], &returned) != nil || returned != name || json.Unmarshal(response.Methods[0][2], &tag) != nil || tag != "verify" || json.Unmarshal(response.Methods[0][1], &result) != nil || result == nil {
		return nil, errConfiguration
	}
	return result, nil
}

func (m management) objects(ctx context.Context, object string, properties []string, singleton bool) ([]map[string]any, error) {
	ids := []any{"singleton"}
	if !singleton {
		query, err := m.call(ctx, object, "query", map[string]any{"limit": 16, "calculateTotal": true})
		if err != nil {
			return nil, err
		}
		var ok bool
		ids, ok = query["ids"].([]any)
		if !ok || len(ids) > 16 || query["total"] != float64(len(ids)) || query["position"] != float64(0) {
			return nil, errConfiguration
		}
	}
	result, err := m.call(ctx, object, "get", map[string]any{"ids": ids, "properties": properties})
	if err != nil {
		return nil, err
	}
	list, ok := result["list"].([]any)
	missing, missingOK := result["notFound"].([]any)
	if !ok || !missingOK || len(missing) != 0 || len(list) != len(ids) {
		return nil, errConfiguration
	}
	expected := map[string]bool{}
	for _, raw := range ids {
		id, ok := raw.(string)
		if !ok || id == "" || expected[id] {
			return nil, errConfiguration
		}
		expected[id] = true
	}
	objects := make([]map[string]any, 0, len(list))
	for _, raw := range list {
		v, ok := raw.(map[string]any)
		id, idOK := v["id"].(string)
		if !ok || !idOK || !expected[id] {
			return nil, errConfiguration
		}
		delete(expected, id)
		objects = append(objects, v)
	}
	if len(expected) != 0 {
		return nil, errConfiguration
	}
	return objects, nil
}

// resolved maps creation references in values and map keys to native IDs.
func resolved(v any, ids map[string]string) any {
	switch x := v.(type) {
	case string:
		if strings.HasPrefix(x, "#") {
			return ids[strings.TrimPrefix(x, "#")]
		}
	case map[string]any:
		r := make(map[string]any, len(x))
		for k, v := range x {
			if strings.HasPrefix(k, "#") {
				if id, ok := ids[strings.TrimPrefix(k, "#")]; ok {
					k = id
				}
			}
			r[k] = resolved(v, ids)
		}
		return r
	}
	return v
}

// publicPolicyFields excludes secret collections and targeted secret patch paths.
func publicPolicyFields(value map[string]any) map[string]any {
	fields := make(map[string]any, len(value))
	for key, item := range value {
		root := strings.SplitN(key, "/", 2)[0]
		if root != "credentials" && root != "privateKey" {
			fields[key] = item
		}
	}
	return fields
}

// verifyRemoved requires that no stored object matches a removal's filter.
// The plan removes only by string properties; any other filter is refused.
func (m management) verifyRemoved(ctx context.Context, op operation) error {
	if len(op.Value) == 0 {
		return errConfiguration
	}
	properties := []string{"id"}
	for key, value := range op.Value {
		if _, ok := value.(string); !ok {
			return errConfiguration
		}
		properties = append(properties, key)
	}
	sort.Strings(properties)
	objects, err := m.objects(ctx, op.Object, properties, false)
	if err != nil {
		return err
	}
	for _, object := range objects {
		matches := true
		for key, value := range op.Value {
			matches = matches && object[key] == value
		}
		if matches {
			return errConfiguration
		}
	}
	return nil
}

func (m management) verify(ctx context.Context, plan []byte) error {
	ops, err := planOperations(plan)
	if err != nil {
		return err
	}
	ids := map[string]string{}
	for _, op := range ops {
		// The hourly check's key cannot read this setting, so it misses a change made
		// by hand. The next start restores the declared value.
		if op.Object == "Asn" && m.apiKey != "" {
			continue
		}
		if err := m.verifyOperation(ctx, op, ids); err != nil {
			// Name the object only; values and credentials stay out of the error.
			return objectError{object: op.Object, err: err}
		}
	}
	return nil
}

// verifyOperation reads one planned operation back and records created IDs.
func (m management) verifyOperation(ctx context.Context, op operation, ids map[string]string) error {
	if op.Type == "destroy" {
		return m.verifyRemoved(ctx, op)
	}
	if op.Type == "upsert" || op.Type == "create" {
		properties := map[string]bool{"id": true}
		for _, value := range op.Value {
			fields, ok := value.(map[string]any)
			if !ok {
				return errConfiguration
			}
			for key := range publicPolicyFields(fields) {
				properties[key] = true
			}
		}
		keys := make([]string, 0, len(properties))
		for key := range properties {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		objects, err := m.objects(ctx, op.Object, keys, false)
		if err != nil {
			return err
		}
		if op.Object == "OAuthClient" && m.checkExerciseRegistration {
			for _, object := range objects {
				clientID, _ := object["clientId"].(string)
				if maildrift.IsExerciseClient(clientID) {
					return errExerciseRegistration
				}
			}
		}
		for ref, raw := range op.Value {
			fields := publicPolicyFields(resolved(raw, ids).(map[string]any))
			var match map[string]any
			for _, actual := range objects {
				identity := fields["name"] != nil && reflect.DeepEqual(fields["name"], actual["name"]) && (fields["domainId"] == nil || fields["domainId"] == actual["domainId"])
				if op.Object == "Tracer" && fields["@type"] == "Stdout" {
					identity = actual["@type"] == "Stdout"
				}
				if op.Object == "Certificate" {
					identity = policyMatches(fields["certificate"], actual["certificate"], "")
				}
				if op.Object == "Application" || op.Object == "Role" || op.Object == "MtaInboundThrottle" || op.Object == "Directory" {
					identity = fields["description"] != nil && reflect.DeepEqual(fields["description"], actual["description"])
				}
				if op.Object == "OAuthClient" {
					identity = fields["clientId"] != nil && reflect.DeepEqual(fields["clientId"], actual["clientId"])
					// The server leaves out a secret that is not there, and masks one that is.
					if _, stated := actual["secret"]; !stated {
						actual["secret"] = nil
					}
				}
				if identity {
					if match != nil {
						return errConfiguration
					}
					match = actual
				}
			}
			if match == nil || !policyMatches(fields, match, "") {
				return errConfiguration
			}
			id, ok := match["id"].(string)
			if !ok || id == "" {
				return errConfiguration
			}
			ids[ref] = id
		}
	} else {
		fields := publicPolicyFields(op.Value)
		properties := []string{"id"}
		for key := range fields {
			properties = append(properties, key)
		}
		sort.Strings(properties)
		if op.ID == "" {
			objects, err := m.objects(ctx, op.Object, properties, true)
			if err != nil || len(objects) != 1 || !policyMatches(resolved(fields, ids), objects[0], "") {
				return errConfiguration
			}
		} else {
			id, ok := resolved(op.ID, ids).(string)
			if !ok || id == "" {
				return errConfiguration
			}
			result, err := m.call(ctx, op.Object, "get", map[string]any{"ids": []string{id}, "properties": properties})
			if err != nil {
				return err
			}
			list, ok := result["list"].([]any)
			missing, mok := result["notFound"].([]any)
			if !ok || !mok || len(missing) != 0 || len(list) != 1 || !policyMatches(resolved(fields, ids), list[0], "") {
				return errConfiguration
			}
			actual, ok := list[0].(map[string]any)
			if !ok || actual["id"] != id {
				return errConfiguration
			}
		}
	}
	return nil
}
