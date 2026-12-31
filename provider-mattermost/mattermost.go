// The local actuator talks only to Mattermost's private administrative socket.
// No system administrator token leaves the pod.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type desired struct {
	Owner         string   `json:"owner"`
	Employees     []string `json:"employees"`
	Internal      string   `json:"internal"`
	Announcements string   `json:"announcements"`
	Bridge        string   `json:"bridge"`
	Workspaces    string   `json:"workspaces"`
	TokenRevision int      `json:"tokenRevision"`
}

var username = regexp.MustCompile("^[a-z][a-z0-9._-]{2,31}$")
var id = regexp.MustCompile("^[a-z0-9]{26}$")
var invalid = errors.New("unexpected Mattermost state")

func (d desired) valid() bool {
	if d.Internal != "internal" || d.Announcements != "announcements" || d.Workspaces != "ActivePortalWorkspaces" || d.TokenRevision < 1 || len(d.Employees) > 50 {
		return false
	}
	seen := map[string]bool{}
	for _, u := range append([]string{d.Owner, d.Bridge}, d.Employees...) {
		if !username.MatchString(u) || seen[u] {
			return false
		}
		seen[u] = true
	}
	return true
}

type connection struct {
	Team          string `json:"team"`
	Owner         string `json:"owner"`
	Bridge        string `json:"bridge"`
	Announcements string `json:"announcements"`
	Workspaces    string `json:"workspaces"`
	Token         string `json:"token"`
	TokenID       string `json:"tokenID"`
	Revision      int    `json:"revision"`
}

type endpoint struct {
	client      *http.Client
	base        string
	auth        func() (string, error)
	beforeWrite func(context.Context) error
}

func socket(path string) endpoint {
	return endpoint{client: &http.Client{Timeout: 5 * time.Second, CheckRedirect: noRedirect, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", path)
		},
	}}, base: "http://localhost/api/v4"}
}
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

type status int

func (s status) Error() string { return fmt.Sprintf("API status %d", s) }
func (e endpoint) call(ctx context.Context, method, path string, body, out any) error {
	if method != http.MethodGet && e.beforeWrite != nil {
		if err := e.beforeWrite(ctx); err != nil {
			return err
		}
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return invalid
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, reader)
	if err != nil {
		return invalid
	}
	if e.auth != nil {
		token, err := e.auth()
		if err != nil {
			return invalid
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	if method == "PATCH" {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return errors.New("API unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return status(resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	const maxResponse = 2 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse || json.Unmarshal(data, out) != nil {
		return invalid
	}
	return nil
}

type record struct {
	ID, Username, Email, Roles, Name, Type string
	Team                                   string `json:"team_id"`
	User                                   string `json:"user_id"`
	Deleted                                int64  `json:"delete_at"`
	Open                                   bool   `json:"allow_open_invite"`
	Description                            string `json:"description"`
	Purpose                                string `json:"purpose"`
}

func (e endpoint) user(ctx context.Context, name, password string, admin bool, expectedID string) (string, error) {
	var u record
	email := name + "\x40staff.invalid"
	err := e.call(ctx, "GET", "/users/username/"+name, nil, &u)
	if err == status(404) && expectedID == "" {
		err = e.call(ctx, "POST", "/users", map[string]string{"email": email, "username": name, "password": password}, &u)
	} else if err == nil && expectedID == "" {
		return "", invalid
	}
	if err != nil {
		return "", err
	}
	roles := strings.Fields(u.Roles)
	validRoles := slices.Equal(roles, []string{"system_user"})
	if admin {
		validRoles = len(roles) == 2 && slices.Contains(roles, "system_user") && slices.Contains(roles, "system_admin")
	}
	if !id.MatchString(u.ID) || (expectedID != "" && u.ID != expectedID) || u.Deleted != 0 || u.Username != name || u.Email != email || !validRoles {
		return "", invalid
	}
	return u.ID, nil
}

func (e endpoint) retire(ctx context.Context, name, expectedID string) error {
	if !username.MatchString(name) || !id.MatchString(expectedID) {
		return invalid
	}
	var u record
	err := e.call(ctx, "GET", "/users/username/"+name, nil, &u)
	if err == status(404) {
		return nil
	}
	if err != nil {
		return err
	}
	if u.ID != expectedID || u.Username != name || u.Email != name+"\x40staff.invalid" || u.Roles != "system_user" {
		return invalid
	}
	if u.Deleted != 0 {
		return nil
	}
	return e.call(ctx, "PUT", "/users/"+u.ID+"/active", map[string]bool{"active": false}, nil)
}

const managedGroup = "Managed by the Devantler Tech Mattermost provider."

const (
	bridgeCustody = "_bridge"
	ownerCustody  = "_owner"
)

func (e endpoint) group(ctx context.Context, team, name, display, expectedID string, members []string) (string, error) {
	var obj record
	collection, lookup, kind := "/teams", "/teams/name/"+name, "I"
	markerField := "description"
	if team != "" {
		collection, lookup, kind = "/channels", "/teams/"+team+"/channels/name/"+name, "P"
		markerField = "purpose"
	}
	err := e.call(ctx, "GET", lookup, nil, &obj)
	if err == status(404) && expectedID == "" {
		fields := map[string]string{"name": name, "display_name": display, "type": kind, markerField: managedGroup}
		if team != "" {
			fields["team_id"] = team
		}
		err = e.call(ctx, "POST", collection, fields, &obj)
	}
	if err != nil {
		return "", err
	}
	marker := obj.Description
	if team != "" {
		marker = obj.Purpose
	}
	if !id.MatchString(obj.ID) || (expectedID != "" && obj.ID != expectedID) || marker != managedGroup || obj.Deleted != 0 || obj.Name != name || obj.Type != kind || obj.Open || obj.Team != team {
		return "", invalid
	}
	path := collection + "/" + obj.ID + "/members"
	var current []record
	filter := "in_team="
	if team != "" {
		filter = "in_channel="
	}
	if err = e.call(ctx, "GET", "/users?per_page=200&"+filter+obj.ID, nil, &current); err != nil {
		return "", err
	}
	// A complete set is required before editing an exclusive membership list.
	if len(current) >= 200 {
		return "", invalid
	}
	present := map[string]bool{}
	for _, m := range current {
		if _, duplicate := present[m.ID]; !id.MatchString(m.ID) || duplicate {
			return "", invalid
		}
		present[m.ID] = m.Deleted == 0
	}
	for _, member := range members {
		if present[member] {
			continue
		}
		payload := map[string]string{"user_id": member}
		if team == "" {
			payload["team_id"] = obj.ID
		}
		if err = e.call(ctx, "POST", path, payload, nil); err != nil {
			return "", err
		}
	}
	for member, active := range present {
		if !active || slices.Contains(members, member) {
			continue
		}
		if err = e.call(ctx, "DELETE", path+"/"+member, nil, nil); err != nil {
			return "", err
		}
	}
	return obj.ID, nil
}

// A successful pass returns connection data only for an ordinary portal user.
// The first pass on a new database creates the staff owner before anyone else.
func (e endpoint) reconcile(ctx context.Context, d desired, passwords map[string]string, old connection, previousStaff map[string]string) (connection, map[string]string, error) {
	if !d.valid() {
		return connection{}, nil, invalid
	}
	var c connection
	var err error
	staffNames := append([]string{d.Owner}, d.Employees...)
	staffIDs := make(map[string]string, len(staffNames)+1)
	for _, name := range staffNames {
		if len(passwords[name]) < 20 {
			return connection{}, nil, invalid
		}
	}
	ownerID, bridgeID := previousStaff[ownerCustody], previousStaff[bridgeCustody]
	if old.Bridge != "" || old.Owner != "" {
		if !id.MatchString(old.Owner) || !id.MatchString(old.Bridge) ||
			(ownerID != "" && ownerID != old.Owner) || (bridgeID != "" && bridgeID != old.Bridge) {
			return connection{}, nil, invalid
		}
		ownerID, bridgeID = old.Owner, old.Bridge
	}
	if bridgeID != "" {
		c.Bridge, err = e.user(ctx, d.Bridge, "", false, bridgeID)
		if err != nil {
			return connection{}, nil, fmt.Errorf("bridge: %w", err)
		}
		staffIDs[bridgeCustody] = c.Bridge
	}
	var employees []string
	for _, name := range staffNames {
		wantedID := previousStaff[name]
		if name == d.Owner {
			wantedID = ownerID
		}
		uid, err := e.user(ctx, name, passwords[name], name == d.Owner, wantedID)
		if err != nil {
			return connection{}, staffIDs, fmt.Errorf("employee: %w", err)
		}
		if name == d.Owner {
			c.Owner = uid
			staffIDs[ownerCustody] = uid
		} else {
			staffIDs[name] = uid
		}
		employees = append(employees, uid)
	}
	if c.Bridge == "" {
		c.Bridge, err = e.user(ctx, d.Bridge, rand.Text()+"!7aA", false, "")
		if err != nil {
			return connection{}, staffIDs, fmt.Errorf("bridge: %w", err)
		}
		staffIDs[bridgeCustody] = c.Bridge
	}
	staff, err := e.group(ctx, "", "employees", "Employees", "", employees)
	if err != nil {
		return connection{}, staffIDs, fmt.Errorf("employees: %w", err)
	}
	if _, err = e.group(ctx, staff, d.Internal, "Internal", "", employees); err != nil {
		return connection{}, staffIDs, fmt.Errorf("internal: %w", err)
	}
	portal := []string{c.Owner, c.Bridge}
	c.Team, err = e.group(ctx, "", "customers", "Customers", old.Team, portal)
	if err != nil {
		return connection{}, staffIDs, fmt.Errorf("customers: %w", err)
	}
	c.Announcements, err = e.group(ctx, c.Team, d.Announcements, "Announcements", old.Announcements, portal)
	if err != nil {
		return connection{}, staffIDs, fmt.Errorf("announcements: %w", err)
	}
	c.Workspaces = d.Workspaces
	c.Revision = d.TokenRevision
	c, err = e.ensureToken(ctx, c, old)
	if err != nil {
		return connection{}, staffIDs, err
	}
	return c, staffIDs, nil
}

type accessToken struct {
	ID, Token, Description string
	User                   string `json:"user_id"`
	Active                 bool   `json:"is_active"`
}

func (e endpoint) ensureToken(ctx context.Context, c, old connection) (connection, error) {
	path := "/users/" + c.Bridge + "/tokens"
	var tokens []accessToken
	if err := e.call(ctx, "GET", path+"?per_page=200", nil, &tokens); err != nil {
		return connection{}, err
	}
	if len(tokens) >= 200 {
		return connection{}, invalid
	}
	const prefix = "portal-managed-"
	var stale []string
	ids := make(map[string]bool, len(tokens))
	for _, t := range tokens {
		if !t.Active {
			continue
		}
		label, managed := strings.CutPrefix(t.Description, prefix)
		revision, revisionErr := strconv.ParseUint(label, 10, 31)
		if t.User != c.Bridge || !id.MatchString(t.ID) || ids[t.ID] || !managed || revisionErr != nil || revision == 0 || strconv.FormatUint(revision, 10) != label {
			return connection{}, invalid
		}
		ids[t.ID] = true
		if t.ID == old.TokenID && old.Revision == c.Revision && int(revision) == c.Revision && id.MatchString(old.Token) {
			c.TokenID, c.Token = t.ID, old.Token
			continue
		}
		stale = append(stale, t.ID)
	}
	// Remove old tokens and interrupted publications only after the full list is verified.
	for _, tokenID := range stale {
		if err := e.call(ctx, "POST", "/users/tokens/revoke", map[string]string{"token_id": tokenID}, nil); err != nil {
			return connection{}, err
		}
	}
	if c.Token != "" {
		return c, nil
	}
	var t accessToken
	if err := e.call(ctx, "POST", path, map[string]string{"description": fmt.Sprintf("%s%d", prefix, c.Revision)}, &t); err != nil {
		return connection{}, err
	}
	if !t.Active || t.User != c.Bridge || !id.MatchString(t.ID) || !id.MatchString(t.Token) {
		return connection{}, invalid
	}
	c.TokenID, c.Token = t.ID, t.Token
	return c, nil
}
