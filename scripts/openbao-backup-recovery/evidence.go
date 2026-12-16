package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const maxSnapshotBytes int64 = 256 << 20

var credentialPaths = []string{"apps/private-mail/admin", "apps/private-mail/maintainer", "apps/private-mail/agent"}
var snapshotETag = regexp.MustCompile(`^"[a-fA-F0-9]{32}(?:-[1-9][0-9]{0,5})?"$`)
var errEvidence = errors.New("recovery evidence is incomplete or invalid")

type snapshotObject struct {
	Key, ETag    string
	Size         int64
	LastModified time.Time
}

type snapshotInventory struct {
	newest snapshotObject
	oldest time.Time
	count  int
}

// selectSnapshot examines the entire bounded listing, rather than trusting its last line.
func selectSnapshot(objects []snapshotObject, start, end, now time.Time) (snapshotInventory, error) {
	const keyTime = "openbao-20060102-150405.snap"
	if len(objects) == 0 || len(objects) > 256 || start.IsZero() || end.Before(start) {
		return snapshotInventory{}, errEvidence
	}
	var inventory snapshotInventory
	var newest time.Time
	maxTime := now.Add(5 * time.Minute)
	seen := make(map[string]bool, len(objects))
	for i, object := range objects {
		name, found := strings.CutPrefix(object.Key, snapshotPrefix)
		stamp, err := time.Parse(keyTime, name)
		if !found || err != nil || stamp.Format(keyTime) != name || seen[object.Key] || !snapshotETag.MatchString(object.ETag) ||
			object.Size <= 0 || object.Size > maxSnapshotBytes || object.LastModified.IsZero() ||
			stamp.After(maxTime) || object.LastModified.After(maxTime) {
			return snapshotInventory{}, errEvidence
		}
		seen[object.Key] = true
		// The key records when the backup was taken, even after a later upload.
		if i == 0 || stamp.Before(inventory.oldest) {
			inventory.oldest = stamp
		}
		if i == 0 || stamp.After(newest) {
			newest = stamp
			inventory.newest = object
		}
	}
	start = start.Add(-5 * time.Second)
	end = end.Add(5 * time.Second)
	if newest.Before(start) || newest.After(end) || inventory.newest.LastModified.Before(start) || inventory.newest.LastModified.After(end) {
		return snapshotInventory{}, errEvidence
	}
	inventory.count = len(objects)
	return inventory, nil
}

// recordValue retains number spelling and requires a complete credential object.
func recordValue(raw json.RawMessage) (map[string]any, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v map[string]any
	if d.Decode(&v) != nil || d.Decode(new(any)) != io.EOF || len(v) == 0 {
		return nil, false
	}
	// The declared PushSecrets seed a password-only record. Account identity is
	// bound by the fixed credential path; an optional username is metadata.
	password, ok := v["password"].(string)
	if !ok || !regexp.MustCompile(`^[!-~]{40,256}$`).MatchString(password) || strings.HasPrefix(password, "REPLACE_") || strings.HasPrefix(password, "CHANGE_ME") {
		return nil, false
	}
	if value, present := v["username"]; present {
		username, ok := value.(string)
		if !ok || !regexp.MustCompile(`^[A-Za-z0-9._@+-]{1,254}$`).MatchString(username) {
			return nil, false
		}
	}
	return v, true
}

// recordsEqual requires every original field in all three fixed recovery records.
func recordsEqual(expected, actual map[string]json.RawMessage) bool {
	if len(expected) != len(credentialPaths) || len(actual) != len(credentialPaths) {
		return false
	}
	for _, path := range credentialPaths {
		e, ok1 := recordValueAtPath(path, expected[path])
		a, ok2 := recordValueAtPath(path, actual[path])
		if !ok1 || !ok2 || !reflect.DeepEqual(e, a) {
			return false
		}
	}
	return true
}

// privateInput refuses links, special files, shared permissions and truncated reads.
func privateInput(path string, limit int64) (result []byte, resultErr error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errEvidence
	}
	defer func() {
		if f.Close() != nil {
			result, resultErr = nil, errEvidence
		}
	}()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() <= 0 || info.Size() > limit {
		return nil, errEvidence
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Getuid()) {
		return nil, errEvidence
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) != info.Size() || int64(len(b)) > limit {
		return nil, errEvidence
	}
	return b, nil
}
