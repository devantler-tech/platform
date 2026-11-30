package main

// webmailClientID is the client ID the webmail signs in with (OAUTH_CLIENT_ID of its
// deployment).
const webmailClientID = "bulwark"

// webmailRegistration registers the webmail with a 1.x server, which refuses a client
// that it does not know. Its callback carries the language of its pages. Without the
// deployment's flag nothing is declared, and a stored registration stays.
func webmailRegistration(host string) []map[string]any {
	if host == "" {
		return nil
	}
	redirects := map[string]bool{}
	for _, language := range []string{"da", "en"} {
		redirects["https://"+host+"/"+language+"/auth/callback"] = true
	}
	return []map[string]any{{"@type": "upsert", "object": "OAuthClient", "matchOn": []string{"clientId"}, "value": map[string]any{"webmail": map[string]any{
		"clientId": webmailClientID, "description": "Webmail", "redirectUris": redirects,
		"scopes":     map[string]bool{"mail": true, "contacts": true, "calendars": true, "files": true},
		"grantTypes": map[string]bool{"authorizationCode": true, "refreshToken": true},
	}}}}
}
