// Command check-business-disclosure-reader validates one rendered business site
// OpenBao payload: a role from the vault-config Job, or a policy from its
// Crossplane Policy resource.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"

	"github.com/devantler-tech/platform/internal/strictjson"
)

func expectedPayload(kind string) string {
	switch kind {
	case "stalwart-role":
		return `{
"audience":"vault",
"bound_service_account_names":["business-site-stalwart-calendar"],
"bound_service_account_namespaces":["business-site"],
"token_policies":["app-business-site-stalwart-calendar-readonly"],
"token_no_default_policy":true,"token_ttl":600,"token_max_ttl":600}`
	case "stalwart-policy":
		return `{"path":{
"secret/data/apps/business-site/portal-calendar-stalwart":{"capabilities":["read"]},
"auth/token/lookup-self":{"capabilities":["read"]},
"auth/token/revoke-self":{"capabilities":["update"]}}}`
	case "role":
		return `{
"bound_service_account_names":["business-site"],
"bound_service_account_namespaces":["business-site"],
"token_policies":["app-business-site-disclosure-readonly"],
"token_no_default_policy":true,"token_ttl":3600,"token_max_ttl":3600}`
	case "policy":
		return `{"path":{
"secret/data/apps/business-site/public-disclosure":{"capabilities":["read"]},
"secret/data/apps/business-site/smtp":{"capabilities":["read"]},
"secret/data/apps/business-site/numina":{"capabilities":["read"]},
"secret/data/apps/business-site/stripe":{"capabilities":["read"]},
"secret/data/apps/business-site/stripe-test":{"capabilities":["read"]},
"secret/data/apps/business-site/portal-calendar-google":{"capabilities":["read"]},
"auth/token/lookup-self":{"capabilities":["read"]},
"auth/token/revoke-self":{"capabilities":["update"]}}}`
	case "preview-role":
		return `{
"bound_service_account_names":["business-site-preview-secrets"],
"bound_service_account_namespaces":["business-site-dev"],
"token_policies":["app-business-site-preview-readonly"],
"token_no_default_policy":true,"token_ttl":3600,"token_max_ttl":3600}`
	case "preview-dex-role":
		return `{
"bound_service_account_names":["business-site-preview-dex-secrets"],
"bound_service_account_namespaces":["customer-identity"],
"token_policies":["app-business-site-preview-dex-readonly"],
"token_no_default_policy":true,"token_ttl":3600,"token_max_ttl":3600}`
	case "preview-policy":
		return `{"path":{
"secret/data/apps/business-site-dev/oidc":{"capabilities":["read"]},
"secret/data/apps/business-site-dev/portal-migrator":{"capabilities":["read"]},
"secret/data/apps/business-site-dev/portal-web":{"capabilities":["read"]},
"secret/data/apps/business-site-dev/portal-db-ca":{"capabilities":["read"]},
"auth/token/lookup-self":{"capabilities":["read"]},
"auth/token/revoke-self":{"capabilities":["update"]}}}`
	case "preview-dex-policy":
		return `{"path":{
"secret/data/apps/business-site-dev/oidc":{"capabilities":["read"]},
"auth/token/lookup-self":{"capabilities":["read"]},
"auth/token/revoke-self":{"capabilities":["update"]}}}`
	case "icloud-role":
		return `{
"audience":"vault",
"bound_service_account_names":["business-site-icloud-calendar"],
"bound_service_account_namespaces":["business-site"],
"token_policies":["app-business-site-icloud-calendar-readonly"],
"token_no_default_policy":true,"token_ttl":600,"token_max_ttl":600}`
	case "icloud-policy":
		return `{"path":{
"secret/data/apps/business-site/portal-calendar-icloud":{"capabilities":["read"]},
"auth/token/lookup-self":{"capabilities":["read"]},
"auth/token/revoke-self":{"capabilities":["update"]}}}`
	default:
		return ""
	}
}

func run(args []string, input io.Reader) error {
	if len(args) != 1 || expectedPayload(args[0]) == "" {
		return errors.New("expected a business site role or policy")
	}
	const maxBytes = 16 << 10
	body, err := io.ReadAll(io.LimitReader(input, maxBytes+1))
	if err != nil || len(body) > maxBytes {
		return errors.New("unreadable or oversized payload")
	}
	// The same maintained parser used for other platform evidence rejects both
	// duplicate members and trailing documents before a map decode can erase them.
	if err := strictjson.Validate(body, nil); err != nil {
		return errors.New("ambiguous or malformed payload")
	}
	var actual, expected any
	if json.Unmarshal(body, &actual) != nil || json.Unmarshal([]byte(expectedPayload(args[0])), &expected) != nil || !reflect.DeepEqual(actual, expected) {
		return errors.New("payload differs from the dedicated reader contract")
	}
	return nil
}

func main() {
	if err := run(os.Args[1:], os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
