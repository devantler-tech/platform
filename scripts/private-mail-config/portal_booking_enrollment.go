package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const bookingCredentialDescription = "Managed portal calendar connection"
const bookingEnrollmentJournal = "booking-enrollment.pending.json"
const bookingEnrollmentStaged = "staged"

var bookingCollectionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var managedAppPassword = regexp.MustCompile(`^app_[A-Za-z0-9_-]{1,512}$`)
var enrollmentAttemptToken = regexp.MustCompile(`^[A-Z2-7]{26}$`)

type bookingProjection struct {
	Origin           string `json:"origin"`
	OwnedCalendar    string `json:"ownedCalendar"`
	AccountID        string `json:"accountId"`
	PrincipalID      string `json:"principalId"`
	Username         string `json:"username"`
	Password         string `json:"password"`
	AccessProofStart string `json:"accessProofStart"`
	AccessProofEnd   string `json:"accessProofEnd"`
}

type bookingEnrollmentAttempt struct {
	Description  string            `json:"description"`
	CredentialID string            `json:"credentialId,omitempty"`
	Projection   bookingProjection `json:"projection"`
}

// enrollPortalBooking is called only while the bootstrap holds the mail-store
// lock and owns the loopback recovery server. The caller supplies a private
// output directory for the separately authorized verification and OpenBao steps.
// It returns a fixed stage name so provider and filesystem errors stay private.
func (m management) enrollPortalBooking(ctx context.Context, dir, host, domain, owner, booking string, start time.Time) string {
	if !filepath.IsAbs(dir) || !hostnameUnder(host, domain) || len(domain) > 200 ||
		!jmapIDPattern.MatchString(owner) || !jmapIDPattern.MatchString(booking) || owner == booking {
		return "configuration"
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return "staging-directory"
	}
	output := filepath.Join(dir, "verification.json")
	if _, err := os.Lstat(output); !os.IsNotExist(err) {
		return "output-preflight"
	}
	username := portalBookingName + "@" + domain
	href, err := m.bookingDefaultCollection(ctx, booking, username)
	if err != nil {
		return "calendar-discovery"
	}
	projection := bookingProjection{
		Origin: "https://" + host, OwnedCalendar: href, AccountID: booking, PrincipalID: owner, Username: username,
		AccessProofStart: start.UTC().Format(time.RFC3339),
		AccessProofEnd:   start.Add(bookingAccessProofDuration).UTC().Format(time.RFC3339),
	}
	attempt, err := readBookingEnrollment(dir, projection)
	if err != nil {
		return "journal-read"
	}
	credentials, err := m.managedAppPasswords(ctx, booking)
	if err != nil {
		return "credential-inventory"
	}
	journal := filepath.Join(dir, bookingEnrollmentJournal)
	if attempt.CredentialID == "" {
		// Stalwart cannot return the secret for an issued credential. An
		// existing credential with no receipt requires explicit recovery.
		if len(credentials) != 0 {
			return "untracked-credential"
		}
		if attempt.Description == "" {
			attempt = bookingEnrollmentAttempt{
				Description: bookingCredentialDescription + " " + rand.Text(), Projection: projection,
			}
			if err := writePrivateEnrollment(journal, attempt, false, 0600); err != nil {
				return "journal-create"
			}
		}
		id, secret, err := m.createManagedAppPassword(ctx, booking, "portal", attempt.Description)
		if err != nil {
			return "issuance"
		}
		attempt.CredentialID, attempt.Projection.Password = id, secret
		// Persist the one-time receipt before the readback so a transient
		// provider or projection failure can resume the same issuance.
		if err := writePrivateEnrollment(journal, attempt, true, 0600); err != nil {
			return "receipt-write"
		}
		credentials, err = m.managedAppPasswords(ctx, booking)
		if err != nil {
			return "credential-readback"
		}
	}
	if len(credentials) != 1 {
		return "credential-readback"
	}
	record, _ := credentials[0].(map[string]any)
	if record["id"] != attempt.CredentialID || record["description"] != attempt.Description || record["secret"] != nil {
		return "credential-readback"
	}
	if err := writePrivateEnrollment(output, attempt.Projection, false, 0600); err != nil {
		return "output-write"
	}
	_ = os.Remove(journal)
	return bookingEnrollmentStaged
}

func (m management) createManagedAppPassword(ctx context.Context, account, ref, description string) (string, string, error) {
	created, err := m.call(ctx, "AppPassword", "set", map[string]any{
		"accountId": account, "create": map[string]any{ref: map[string]any{
			"description": description, "permissions": map[string]string{"@type": "Inherit"},
		}},
	})
	if err != nil || created["accountId"] != account || created["notCreated"] != nil {
		return "", "", errConfiguration
	}
	items, _ := created["created"].(map[string]any)
	credential, _ := items[ref].(map[string]any)
	id, _ := credential["id"].(string)
	secret, _ := credential["secret"].(string)
	if len(items) != 1 || !jmapIDPattern.MatchString(id) || !managedAppPassword.MatchString(secret) {
		return "", "", errConfiguration
	}
	return id, secret, nil
}

func readBookingEnrollment(dir string, projection bookingProjection) (bookingEnrollmentAttempt, error) {
	info, err := os.Lstat(filepath.Join(dir, bookingEnrollmentJournal))
	if os.IsNotExist(err) {
		return bookingEnrollmentAttempt{}, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return bookingEnrollmentAttempt{}, errConfiguration
	}
	data, err := privateInput(dir, bookingEnrollmentJournal, 4096)
	var attempt bookingEnrollmentAttempt
	if err != nil || json.Unmarshal(data, &attempt) != nil {
		return bookingEnrollmentAttempt{}, errConfiguration
	}
	token, matches := strings.CutPrefix(attempt.Description, bookingCredentialDescription+" ")
	withoutSecret := attempt.Projection
	withoutSecret.Password = ""
	if !matches || !enrollmentAttemptToken.MatchString(token) || withoutSecret != projection ||
		attempt.CredentialID == "" && attempt.Projection.Password != "" ||
		attempt.CredentialID != "" && (!jmapIDPattern.MatchString(attempt.CredentialID) || !managedAppPassword.MatchString(attempt.Projection.Password)) {
		return bookingEnrollmentAttempt{}, errConfiguration
	}
	return attempt, nil
}

func writePrivateEnrollment(path string, value any, replace bool, mode os.FileMode) error {
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".managed-enrollment-")
	if err != nil {
		return errConfiguration
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	defer func() { _ = temp.Close() }()
	if json.NewEncoder(temp).Encode(value) != nil || temp.Chmod(mode) != nil || temp.Sync() != nil || temp.Close() != nil {
		return errConfiguration
	}
	if replace {
		err = os.Rename(temp.Name(), path)
	} else {
		err = os.Link(temp.Name(), path)
	}
	if err != nil {
		return errConfiguration
	}
	folder, err := os.Open(dir)
	if err != nil {
		return errConfiguration
	}
	defer func() { _ = folder.Close() }()
	if folder.Sync() != nil {
		return errConfiguration
	}
	return nil
}

func (m management) bookingDefaultCollection(ctx context.Context, booking, username string) (string, error) {
	calendars, err := m.callJMAP(ctx, "Calendar/get", calendarCapability, map[string]any{
		"accountId": booking, "properties": []string{"id", "isDefault"},
	})
	if err != nil || calendars["accountId"] != booking {
		return "", errConfiguration
	}
	list, err := bookingEnrollmentList(calendars)
	if err != nil || len(list) != 1 {
		return "", errConfiguration
	}
	calendar, _ := list[0].(map[string]any)
	id, _ := calendar["id"].(string)
	if calendar["isDefault"] != true || !jmapIDPattern.MatchString(id) {
		return "", errConfiguration
	}
	return m.bookingOwnedCalendarHref(ctx, username)
}

// JMAP proves the account owns exactly one calendar and that it is the default.
// The DAV listing supplies that stored collection's path.
func (m management) bookingOwnedCalendarHref(ctx context.Context, username string) (string, error) {
	const properties = `<D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/></D:prop></D:propfind>`
	const limit = 64 * 1024
	home := "/dav/cal/" + username + "/"
	req, err := m.authenticatedRequest(ctx, "PROPFIND", "/dav/cal/"+url.PathEscape(username)+"/", strings.NewReader(properties))
	if err != nil {
		return "", err
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml")
	resp, err := m.client.Do(req)
	if err != nil {
		return "", errConfiguration
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusMultiStatus {
		return "", errConfiguration
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit {
		return "", errConfiguration
	}
	var result struct {
		XMLName   xml.Name `xml:"DAV: multistatus"`
		Responses []struct {
			Href  string `xml:"DAV: href"`
			Props []struct {
				Status string `xml:"DAV: status"`
				Prop   struct {
					ResourceType struct {
						Calendar *struct{} `xml:"urn:ietf:params:xml:ns:caldav calendar"`
					} `xml:"DAV: resourcetype"`
				} `xml:"DAV: prop"`
			} `xml:"DAV: propstat"`
		} `xml:"DAV: response"`
	}
	if xml.Unmarshal(raw, &result) != nil {
		return "", errConfiguration
	}
	found, sawHome := "", false
	for _, entry := range result.Responses {
		path, err := url.Parse(entry.Href)
		if err != nil || path.IsAbs() || path.Host != "" || path.ForceQuery || path.RawQuery != "" || path.Fragment != "" {
			return "", errConfiguration
		}
		if path.Path == home || path.Path+"/" == home {
			if sawHome {
				return "", errConfiguration
			}
			sawHome = true
			continue
		}
		collection, underHome := strings.CutPrefix(path.Path, home)
		collection = strings.TrimSuffix(collection, "/")
		if !underHome || !bookingCollectionName.MatchString(collection) {
			return "", errConfiguration
		}
		for _, prop := range entry.Props {
			if status := strings.Fields(prop.Status); len(status) >= 2 && status[1] == "200" && prop.Prop.ResourceType.Calendar != nil {
				if found != "" {
					return "", errConfiguration
				}
				found = home + collection + "/"
			}
		}
	}
	if !sawHome || found == "" {
		return "", errConfiguration
	}
	return found, nil
}

func (m management) managedAppPasswords(ctx context.Context, account string) ([]any, error) {
	result, err := m.call(ctx, "AppPassword", "get", map[string]any{
		"accountId": account, "properties": []string{"id", "description"},
	})
	if err != nil || result["accountId"] != account {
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
