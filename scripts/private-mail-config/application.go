package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"regexp"
	"syscall"
)

const legacyApplicationAssetPath = "/usr/local/share/stalwart/webui.zip"

var administrationAssetURI = regexp.MustCompile(`^file:///usr/local/share/stalwart/webui-[0-9a-f]{64}\.zip$`)

func applicationAssetPath(digest string) string {
	return "/usr/local/share/stalwart/webui-" + digest + ".zip"
}

//go:embed webui-pins.json
var applicationReleaseJSON []byte

//go:embed webui-v1-pins.json
var applicationV1ReleaseJSON []byte

//go:embed webui-v1.3-pins.json
var applicationV13ReleaseJSON []byte

// pinnedApplicationDigestFor binds the selected server schema to its reviewed UI.
func pinnedApplicationDigestFor(version string) (string, error) {
	profile, err := schemaFor(version)
	if err != nil {
		return "", err
	}
	metadata := applicationReleaseJSON
	switch profile.version {
	case "1.2.1":
		metadata = applicationV1ReleaseJSON
	case "1.3.2":
		metadata = applicationV13ReleaseJSON
	}
	var release struct {
		Version       string `json:"version"`
		URL           string `json:"url"`
		SHA256        string `json:"sha256"`
		LicenseSHA256 string `json:"license_sha256"`
	}
	d := json.NewDecoder(bytes.NewReader(metadata))
	d.DisallowUnknownFields()
	if d.Decode(&release) != nil || d.Decode(new(any)) != io.EOF {
		return "", errConfiguration
	}
	digest, err := hex.DecodeString(release.SHA256)
	if err != nil || len(digest) != sha256.Size {
		return "", errConfiguration
	}
	return release.SHA256, nil
}

// The web interface of 2.3.0 is 1.2 MB. stage-webui.sh downloads no more than this either.
const maxWebUIBytes = 2 << 20

func verifyApplicationAsset(path, digest string) (result error) {
	expected, err := hex.DecodeString(digest)
	if err != nil || len(expected) != sha256.Size {
		return errConfiguration
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errConfiguration
	}
	defer func() {
		if f.Close() != nil {
			result = errConfiguration
		}
	}()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxWebUIBytes {
		return errConfiguration
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxWebUIBytes+1))
	if err != nil || n != info.Size() || n > maxWebUIBytes || !bytes.Equal(h.Sum(nil), expected) {
		return errConfiguration
	}
	return nil
}

// A green listener inventory does not cover applications sharing HTTP. Accept
// only the pinned server's default interface or this image's verified copy.
func validateApplicationsFor(methods [][]json.RawMessage, version string) error {
	profile, err := schemaFor(version)
	if err != nil {
		return err
	}
	var query struct {
		IDs      []string `json:"ids"`
		Total    *int     `json:"total"`
		Position *int     `json:"position"`
	}
	var get struct {
		List []struct {
			ID          string          `json:"id"`
			Description string          `json:"description"`
			Enabled     json.RawMessage `json:"enabled"`
			Enable      json.RawMessage `json:"enable"`
			Resource    string          `json:"resourceUrl"`
			Prefixes    map[string]bool `json:"urlPrefix"`
			Unpack      json.RawMessage `json:"unpackDirectory"`
			OAuth       json.RawMessage `json:"oauthClientId"`
		} `json:"list"`
		Missing []string `json:"notFound"`
	}
	for i, expected := range []string{"x:Application/query", "x:Application/get"} {
		if len(methods[i]) != 3 {
			return errConfiguration
		}
		var name, tag string
		if json.Unmarshal(methods[i][0], &name) != nil || name != expected || json.Unmarshal(methods[i][2], &tag) != nil || tag != []string{"applications-query", "applications-get"}[i] {
			return errConfiguration
		}
	}
	if json.Unmarshal(methods[0][1], &query) != nil || json.Unmarshal(methods[1][1], &get) != nil || query.IDs == nil || query.Total == nil || query.Position == nil || *query.Position != 0 || *query.Total != len(query.IDs) || len(query.IDs) > 1 || get.List == nil || get.Missing == nil || len(get.Missing) != 0 || len(get.List) != len(query.IDs) {
		return errConfiguration
	}
	if len(get.List) == 0 {
		return nil
	}
	app := get.List[0]
	chosen, foreign := app.Enabled, app.Enable
	factoryResource := "https://github.com/stalwartlabs/webui/releases/download/v1.0.11/webui.zip"
	if profile.v1 {
		chosen, foreign = foreign, chosen
		factoryResource = "https://github.com/stalwartlabs/webui/releases/download/v2/webui.zip"
	}
	enabled, err := nativeSchemaBool(chosen, foreign)
	if err != nil {
		return errConfiguration
	}
	var oauthClientID *string
	if json.Unmarshal(app.OAuth, &oauthClientID) != nil || (oauthClientID != nil && (!profile.v1 || *oauthClientID != nativeOIDCClientID)) {
		return errConfiguration
	}
	if app.ID == "" || app.ID != query.IDs[0] || app.Description != "Stalwart Web Interface" || !enabled || !reflect.DeepEqual(app.Prefixes, map[string]bool{"/admin": true, "/account": true}) || !bytes.Equal(bytes.TrimSpace(app.Unpack), []byte("null")) {
		return errConfiguration
	}
	if app.Resource != factoryResource && app.Resource != "file://"+legacyApplicationAssetPath && !administrationAssetURI.MatchString(app.Resource) {
		return errConfiguration
	}
	return nil
}

// observesNativeOIDC reads the managed application's client from a validated
// inventory. Local replay clears the old explicit scopes when restoring local
// sign-in after the dedicated external client has been used.
func observesNativeOIDC(raw []byte) bool {
	var response struct {
		Methods [][]json.RawMessage `json:"methodResponses"`
	}
	var applications struct {
		List []struct {
			ClientID string `json:"oauthClientId"`
		} `json:"list"`
	}
	return json.Unmarshal(raw, &response) == nil && len(response.Methods) > 8 && len(response.Methods[8]) == 3 &&
		json.Unmarshal(response.Methods[8][1], &applications) == nil && len(applications.List) == 1 &&
		applications.List[0].ClientID == nativeOIDCClientID
}
