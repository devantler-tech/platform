package main

import "strings"

const nativeOIDCClientID = "company-mail-admin"
const webmailOIDCClientID = "company-mail-webmail"

type oidcIssuerOption struct{ value string }

func (o *oidcIssuerOption) String() string { return o.value }

func (o *oidcIssuerOption) Set(value string) error {
	if oidcIssuerHost(value) == "" {
		return errConfiguration
	}
	o.value = value
	return nil
}

func oidcIssuerHost(value string) string {
	host, ok := strings.CutPrefix(value, "https://")
	if !ok || !strings.HasPrefix(host, "dex.") || !validHostname(host) {
		return ""
	}
	return host
}

// nativeOIDCPlan accepts only the external administration and webmail audiences.
// Keep their existing local registrations available for independent recovery.
func nativeOIDCPlan(v inputs) []map[string]any {
	authentication := map[string]any{"@type": "update", "object": "Authentication", "value": map[string]any{"directoryId": nil}}
	if v.oidcIssuer == "" {
		return []map[string]any{authentication}
	}
	const directoryRef = "mail-oidc-directory"
	authentication["value"] = map[string]any{"directoryId": "#" + directoryRef}
	directory := map[string]any{
		"@type": "Oidc", "description": "Company Email identity provider", "issuerUrl": v.oidcIssuer,
		"claimUsername": "email", "claimName": nil, "claimGroups": nil, "usernameDomain": nil,
		"acceptedAudiences": map[string]bool{nativeOIDCClientID: true, webmailOIDCClientID: true},
		"allowInvalidCerts": false, "skipAudienceValidation": false, "allowIdTokenClaims": false,
		"lenientIssuerMatch": false, "opaqueTokenValidation": "none", "unscopedTokens": "reject",
	}
	client := map[string]any{
		"clientId": nativeOIDCClientID, "description": "Company Email administration",
		"redirectUris": map[string]bool{
			"https://" + v.webHostname + "/admin/oauth/callback":   true,
			"https://" + v.webHostname + "/account/oauth/callback": true,
		},
		"postLogoutRedirectUris": map[string]bool{}, "secret": nil, "expiresAt": nil,
		"scopes": map[string]bool{"full": true}, "grantTypes": map[string]bool{"authorizationCode": true},
	}
	return []map[string]any{
		{"@type": "upsert", "object": "Directory", "matchOn": []string{"description"}, "value": map[string]any{directoryRef: directory}},
		{"@type": "upsert", "object": "OAuthClient", "matchOn": []string{"clientId"}, "value": map[string]any{"mail-oidc-recovery": client, "webmail": webmailOAuthClient(v.webmailHostname)}},
		authentication,
	}
}
