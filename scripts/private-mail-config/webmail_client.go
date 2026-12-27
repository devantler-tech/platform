package main

// webmailClientID is the client ID the webmail signs in with (OAUTH_CLIENT_ID of its
// deployment).
const webmailClientID = "bulwark"

// webmailLanguages lists the callback locales of the pinned Bulwark release
// (i18n/routing.ts). Check the list whenever the deployed image changes.
var webmailLanguages = []string{"ar", "ca", "cs", "da", "de", "el", "en", "es", "et", "fa", "fr", "he", "hu", "it", "ja", "ko", "lv", "mn", "nb", "nl", "nn", "pl", "pt", "ro", "ru", "sk", "sl", "sv", "th", "tr", "uk", "vi", "zh", "zh-TW"}

// webmailRegistration registers the webmail with a 1.x server, which refuses a client
// that it does not know. Its callback carries the language of its pages, which it takes
// from a cookie or the browser and cannot be told, so all of its languages are
// registered. It sends no address for after the sign-out. Without the deployment's flag
// nothing is declared, and a stored registration stays. A secret would end the server's
// demand for PKCE, and an expiry the sign-in, so both are declared as none.
func webmailRegistration(host string) []map[string]any {
	if host == "" {
		return nil
	}
	return []map[string]any{{"@type": "upsert", "object": "OAuthClient", "matchOn": []string{"clientId"}, "value": map[string]any{"webmail": webmailOAuthClient(host)}}}
}

func webmailOAuthClient(host string) map[string]any {
	redirects := map[string]bool{}
	for _, language := range webmailLanguages {
		redirects["https://"+host+"/"+language+"/auth/callback"] = true
	}
	return map[string]any{
		"clientId": webmailClientID, "description": "Webmail", "redirectUris": redirects, "postLogoutRedirectUris": map[string]bool{},
		"secret": nil, "expiresAt": nil,
		"scopes":     map[string]bool{"mail": true, "contacts": true, "calendars": true, "files": true},
		"grantTypes": map[string]bool{"authorizationCode": true, "refreshToken": true},
	}
}
