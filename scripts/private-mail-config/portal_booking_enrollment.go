package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const bookingCredentialDescription = "Managed portal calendar connection"

var bookingCollectionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var bookingAppPassword = regexp.MustCompile(`^app_[A-Za-z0-9_-]{1,512}$`)

// enrollPortalBooking is called only while the bootstrap holds the mail-store
// lock and owns the loopback recovery server. The caller supplies a private
// output directory for the separately authorized verification and OpenBao steps.
func (m management) enrollPortalBooking(ctx context.Context, dir, host, domain, owner, booking string, start time.Time) error {
	if !filepath.IsAbs(dir) || !hostnameUnder(host, domain) || len(domain) > 200 ||
		!jmapIDPattern.MatchString(owner) || !jmapIDPattern.MatchString(booking) || owner == booking {
		return errConfiguration
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errConfiguration
	}
	output := filepath.Join(dir, "verification.json")
	if _, err := os.Lstat(output); !os.IsNotExist(err) {
		return errConfiguration
	}
	temp, err := os.CreateTemp(dir, ".booking-enrollment-")
	if err != nil {
		return errConfiguration
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	defer func() { _ = temp.Close() }()

	href, err := m.bookingDefaultCollection(ctx, booking)
	if err != nil {
		return err
	}
	credentials, err := m.bookingAppPasswords(ctx, booking)
	if err != nil || len(credentials) != 0 {
		// Stalwart cannot return an existing secret. Preserve it for an
		// independent readback or an explicit recovery after a lost response.
		return errConfiguration
	}
	created, err := m.call(ctx, "AppPassword", "set", map[string]any{
		"accountId": booking, "create": map[string]any{"portal": map[string]any{
			"description": bookingCredentialDescription, "permissions": map[string]string{"@type": "Inherit"},
		}},
	})
	if err != nil || created["accountId"] != booking || created["notCreated"] != nil {
		return errConfiguration
	}
	items, _ := created["created"].(map[string]any)
	credential, _ := items["portal"].(map[string]any)
	id, _ := credential["id"].(string)
	secret, _ := credential["secret"].(string)
	if len(items) != 1 || !jmapIDPattern.MatchString(id) || !bookingAppPassword.MatchString(secret) {
		return errConfiguration
	}
	credentials, err = m.bookingAppPasswords(ctx, booking)
	if err != nil || len(credentials) != 1 {
		return errConfiguration
	}
	record, _ := credentials[0].(map[string]any)
	if record["id"] != id || record["description"] != bookingCredentialDescription || record["secret"] != nil {
		return errConfiguration
	}
	username := portalBookingName + "@" + domain
	projection := map[string]string{
		"origin": "https://" + host, "ownedCalendar": "/dav/cal/" + username + "/" + href + "/",
		"accountId": booking, "principalId": owner, "username": username, "password": secret,
		"accessProofStart": start.UTC().Format(time.RFC3339),
		"accessProofEnd":   start.Add(bookingMarkerDuration).UTC().Format(time.RFC3339),
	}
	if json.NewEncoder(temp).Encode(projection) != nil || temp.Sync() != nil || temp.Close() != nil ||
		os.Link(temp.Name(), output) != nil {
		return errConfiguration
	}
	return nil
}

func (m management) bookingDefaultCollection(ctx context.Context, booking string) (string, error) {
	settings, err := m.call(ctx, "Calendar", "get", map[string]any{
		"ids": []string{"singleton"}, "properties": []string{"defaultHrefName"},
	})
	if err != nil {
		return "", err
	}
	list, err := bookingEnrollmentList(settings)
	if err != nil || len(list) != 1 {
		return "", errConfiguration
	}
	setting, _ := list[0].(map[string]any)
	href, _ := setting["defaultHrefName"].(string)
	if setting["id"] != "singleton" || !bookingCollectionName.MatchString(href) {
		return "", errConfiguration
	}
	calendars, err := m.callJMAP(ctx, "Calendar/get", calendarCapability, map[string]any{
		"accountId": booking, "properties": []string{"id", "isDefault"},
	})
	if err != nil || calendars["accountId"] != booking {
		return "", errConfiguration
	}
	list, err = bookingEnrollmentList(calendars)
	if err != nil || len(list) != 1 {
		return "", errConfiguration
	}
	calendar, _ := list[0].(map[string]any)
	id, _ := calendar["id"].(string)
	if calendar["isDefault"] != true || !jmapIDPattern.MatchString(id) {
		return "", errConfiguration
	}
	return href, nil
}

func (m management) bookingAppPasswords(ctx context.Context, booking string) ([]any, error) {
	result, err := m.call(ctx, "AppPassword", "get", map[string]any{
		"accountId": booking, "properties": []string{"id", "description"},
	})
	if err != nil || result["accountId"] != booking {
		return nil, errConfiguration
	}
	return bookingEnrollmentList(result)
}

func bookingEnrollmentList(result map[string]any) ([]any, error) {
	list, hasList := result["list"].([]any)
	notFound, hasNotFound := result["notFound"].([]any)
	if !hasList || !hasNotFound || len(notFound) > 0 {
		return nil, errConfiguration
	}
	return list, nil
}
