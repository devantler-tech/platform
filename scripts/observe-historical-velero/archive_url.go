package main

import (
	"errors"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var archiveBucket = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
var archiveSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$`)
var archiveSignature = regexp.MustCompile(`^[a-f0-9]{64}$`)

func approvedArchiveURL(raw, endpoint, bucket, prefix, backup, target string, now time.Time) (*url.URL, error) {
	held := errors.New("archive download capability did not match the reviewed object")
	base, err := url.Parse(endpoint)
	if err != nil || !originOnly(base) || !archiveBucket.MatchString(bucket) || !archiveSegment.MatchString(backup) {
		return nil, held
	}
	prefix = strings.Trim(prefix, "/")
	if prefix != "" {
		for _, segment := range strings.Split(prefix, "/") {
			if !archiveSegment.MatchString(segment) {
				return nil, held
			}
		}
	}
	var suffix string
	switch target {
	case "BackupContents":
		suffix = ".tar.gz"
	case "BackupVolumeInfos":
		suffix = "-volumeinfo.json.gz"
	default:
		return nil, held
	}
	expected := "/" + path.Join(bucket, prefix, "backups", backup, backup+suffix)
	signed, err := url.Parse(raw)
	if err != nil || signed.Opaque != "" || signed.Scheme != "https" || signed.Host != base.Host ||
		signed.User != nil || signed.Fragment != "" || signed.Path != expected || signed.EscapedPath() != expected {
		return nil, held
	}
	query, err := url.ParseQuery(signed.RawQuery)
	if err != nil {
		return nil, held
	}
	for _, key := range []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-Signature", "X-Amz-SignedHeaders"} {
		if len(query[key]) != 1 || query.Get(key) == "" {
			return nil, held
		}
	}
	if query.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || query.Get("X-Amz-SignedHeaders") != "host" ||
		!archiveSignature.MatchString(query.Get("X-Amz-Signature")) {
		return nil, held
	}
	issued, err := time.Parse("20060102T150405Z", query.Get("X-Amz-Date"))
	seconds, expirationErr := strconv.Atoi(query.Get("X-Amz-Expires"))
	if err != nil || expirationErr != nil || seconds < 1 || seconds > 600 ||
		issued.After(now.Add(15*time.Second)) || !issued.Add(time.Duration(seconds)*time.Second).After(now) {
		return nil, held
	}
	return signed, nil
}

func originOnly(endpoint *url.URL) bool {
	return endpoint.Opaque == "" && endpoint.Scheme == "https" && endpoint.Hostname() != "" &&
		(endpoint.Port() == "" || endpoint.Port() == "443") && endpoint.User == nil &&
		(endpoint.Path == "" || endpoint.Path == "/") && endpoint.RawQuery == "" && endpoint.Fragment == ""
}
