// Command check-lychee-links separates upstream availability from link errors.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
)

type result struct {
	URL    string `json:"url"`
	Status struct {
		Code    int    `json:"code"`
		Text    string `json:"text"`
		Details string `json:"details"`
	} `json:"status"`
}

type report struct {
	Errors     *int                `json:"errors"`
	Timeouts   *int                `json:"timeouts"`
	ErrorMap   map[string][]result `json:"error_map"`
	TimeoutMap map[string][]result `json:"timeout_map"`
}

func main() {
	if len(os.Args) != 3 || (os.Args[1] != "0" && os.Args[1] != "2") {
		fmt.Fprintln(os.Stderr, "expected the Lychee exit status and JSON report path")
		os.Exit(2)
	}
	data, err := os.ReadFile(os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	blocking, err := classify(os.Stdout, data, os.Args[1] == "0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if blocking > 0 {
		os.Exit(1)
	}
}

func classify(out io.Writer, data []byte, scanPassed bool) (int, error) {
	var scan report
	if err := json.Unmarshal(data, &scan); err != nil {
		return 0, fmt.Errorf("invalid Lychee report: %w", err)
	}
	if !complete(scan.Errors, scan.ErrorMap) || !complete(scan.Timeouts, scan.TimeoutMap) ||
		scanPassed != (*scan.Errors == 0 && *scan.Timeouts == 0) {
		return 0, errors.New("incomplete or inconsistent Lychee report")
	}

	blocking := 0
	for _, outcomes := range []struct {
		rows    map[string][]result
		timeout bool
	}{
		{rows: scan.ErrorMap},
		{rows: scan.TimeoutMap, timeout: true},
	} {
		var sources []string
		for source := range outcomes.rows {
			sources = append(sources, source)
		}
		sort.Strings(sources)

		for _, source := range sources {
			for _, link := range outcomes.rows[source] {
				if link.URL == "" || link.Status.Text == "" {
					return 0, errors.New("invalid link result")
				}
				label := "Availability"
				if !availability(link, outcomes.timeout) {
					label = "Broken link"
					blocking++
				}
				// Quote report data so a URL or error cannot add log lines.
				if _, err := fmt.Fprintf(out, "%s %q in %q: %q\n", label, link.URL, source, link.Status.Text); err != nil {
					return 0, fmt.Errorf("write link result: %w", err)
				}
			}
		}
	}

	if _, err := fmt.Fprintf(out, "Errors..........%d\n", blocking); err != nil {
		return 0, fmt.Errorf("write link summary: %w", err)
	}
	return blocking, nil
}

func complete(count *int, rows map[string][]result) bool {
	if count == nil || *count < 0 || rows == nil {
		return false
	}
	results := 0
	for _, links := range rows {
		if len(links) == 0 {
			return false
		}
		results += len(links)
	}
	// Lychee can deduplicate identical results in its report maps.
	return results <= *count && (results == 0) == (*count == 0)
}

func availability(link result, timeout bool) bool {
	address, err := url.Parse(link.URL)
	if err != nil || address.Hostname() == "" || (address.Scheme != "https" && address.Scheme != "http") {
		return false
	}
	if timeout {
		switch link.Status.Code {
		case 0, http.StatusRequestTimeout, http.StatusGatewayTimeout:
			return link.Status.Details == "Request timed out"
		default:
			return false
		}
	}
	switch link.Status.Code {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	case 0:
		switch link.Status.Details {
		case "Connection refused - server may be down or port blocked":
			return true
		case "Connection failed. Check network connectivity and firewall settings":
			// Lychee uses this message for resets and some DNS or TLS failures.
			// Only the documented hosts with verified intermittent failures qualify.
			host := strings.ToLower(address.Hostname())
			return host == "kubernetes.io" || host == "fluxcd.io"
		}
	}
	return false
}
