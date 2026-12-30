// Verify website and statistics access for two view-only accounts on a disposable Umami instance.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	websiteIDPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	bearerPattern    = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
)

const (
	maxTokenBytes    = 4096
	maxResponseBytes = 64 * 1024
)

type tenant struct {
	websiteID string
	token     string
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) != 5 {
		return errors.New("usage: verify-umami-tenant-access PORT WEBSITE_A TOKEN_FILE_A WEBSITE_B TOKEN_FILE_B")
	}
	port, err := strconv.ParseUint(args[0], 10, 16)
	if err != nil || port == 0 {
		return errors.New("the fixture port must be between 1 and 65535")
	}
	tenants := [2]tenant{{websiteID: strings.ToLower(args[1])}, {websiteID: strings.ToLower(args[3])}}
	if !websiteIDPattern.MatchString(tenants[0].websiteID) || !websiteIDPattern.MatchString(tenants[1].websiteID) ||
		tenants[0].websiteID == tenants[1].websiteID {
		return errors.New("provide two distinct website UUIDs")
	}
	for i, path := range []string{args[2], args[4]} {
		accountToken, err := readToken(path)
		if err != nil {
			return fmt.Errorf("fixture account %d: %w", i+1, err)
		}
		tenants[i].token = accountToken
	}
	if tenants[0].token == tenants[1].token {
		return errors.New("provide a different login token for each fixture account")
	}

	// Use the local port forward directly and never send a token to a redirect target.
	client := &http.Client{
		Transport:     &http.Transport{},
		Timeout:       10 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	base := fmt.Sprintf("http://127.0.0.1:%d/api/websites/", port)
	end := time.Now()
	query := url.Values{
		"startAt": {strconv.FormatInt(end.Add(-24*time.Hour).UnixMilli(), 10)},
		"endAt":   {strconv.FormatInt(end.UnixMilli(), 10)},
	}.Encode()

	var teams [2]string
	for i, account := range tenants {
		var details struct {
			ID     string `json:"id"`
			TeamID string `json:"teamId"`
		}
		if err := get(ctx, client, base+account.websiteID, account.token, http.StatusOK, &details); err != nil {
			return fmt.Errorf("fixture account %d reading its own website: %w", i+1, err)
		}
		teams[i] = strings.ToLower(details.TeamID)
		if !strings.EqualFold(details.ID, account.websiteID) || !websiteIDPattern.MatchString(teams[i]) {
			return fmt.Errorf("fixture account %d did not retrieve the expected team website", i+1)
		}
	}
	if teams[0] == teams[1] {
		return errors.New("the two fixture websites belong to the same team")
	}

	for i, account := range tenants {
		ownStats := base + account.websiteID + "/stats?" + query
		if err := checkStats(ctx, client, ownStats, account.token); err != nil {
			return fmt.Errorf("fixture account %d reading its own statistics: %w", i+1, err)
		}
		otherWebsite := base + tenants[1-i].websiteID
		for _, target := range []string{otherWebsite, otherWebsite + "/stats?" + query} {
			if err := checkDenied(ctx, client, target, account.token); err != nil {
				return fmt.Errorf("fixture account %d checking isolation from the other website: %w", i+1, err)
			}
		}
		if err := checkStats(ctx, client, ownStats, account.token); err != nil {
			return fmt.Errorf("fixture account %d lost access to its own statistics during the check: %w", i+1, err)
		}
	}
	_, err = fmt.Fprintln(out, "Umami tenant access check passed for both fixture accounts.")
	return err
}

func readToken(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxTokenBytes {
		return "", errors.New("expected a readable login token file of at most 4096 bytes")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("cannot open the login token file")
	}
	data, readErr := io.ReadAll(io.LimitReader(file, maxTokenBytes+1))
	closeErr := file.Close()
	token := strings.TrimSpace(string(data))
	if readErr != nil || closeErr != nil || len(data) > maxTokenBytes || !bearerPattern.MatchString(token) {
		return "", errors.New("the login token file does not contain one bearer token")
	}
	return token, nil
}

func checkStats(ctx context.Context, client *http.Client, target, token string) error {
	var stats struct {
		Pageviews *int64 `json:"pageviews"`
		Visitors  *int64 `json:"visitors"`
	}
	if err := get(ctx, client, target, token, http.StatusOK, &stats); err != nil {
		return err
	}
	if stats.Pageviews == nil || stats.Visitors == nil || *stats.Pageviews < 0 || *stats.Visitors < 0 {
		return errors.New("the response did not contain valid pageview and visitor counts")
	}
	return nil
}

func checkDenied(ctx context.Context, client *http.Client, target, token string) error {
	// Umami v3 uses this response when a signed-in user lacks access to a website.
	// The complete error shape also guards against a denial carrying website data.
	var response map[string]map[string]any
	if err := get(ctx, client, target, token, http.StatusUnauthorized, &response); err != nil {
		return err
	}
	details := response["error"]
	if len(response) != 1 || len(details) != 3 || details["message"] != "Unauthorized" ||
		details["code"] != "unauthorized" || details["status"] != float64(http.StatusUnauthorized) {
		return errors.New("the denial did not contain only the Umami authorization error")
	}
	return nil
}

func get(ctx context.Context, client *http.Client, target, token string, want int, result any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return errors.New("could not build the fixture request")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return errors.New("could not reach the fixture API")
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	closeErr := response.Body.Close()
	if response.StatusCode != want {
		return fmt.Errorf("got HTTP %d, want HTTP %d", response.StatusCode, want)
	}
	if readErr != nil || closeErr != nil || len(body) > maxResponseBytes || json.Unmarshal(body, result) != nil {
		return errors.New("the fixture API returned an unreadable JSON response")
	}
	return nil
}
