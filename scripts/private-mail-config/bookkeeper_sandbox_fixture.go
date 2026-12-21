package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const bookkeeperFixtureMessageID = "bookkeeper-sandbox-20261221-a@receipt-fixture.invalid"
const bookkeeperFixturePDFDigest = "efa848ecff9aa1e8b84d4392621e255b6611807aac688b3d1a74336ec55e54be"
const bookkeeperFixtureFilename = "synthetic-invoice-20261221-a.pdf"
const bookkeeperFixtureInventoryLimit = 32
const bookkeeperFixtureMailCapability = "urn:ietf:params:jmap:mail"
const bookkeeperFixtureReceiptFile = "bookkeeper-sandbox-fixture.json"

//go:embed bookkeeper-sandbox-receipt.eml
var bookkeeperFixtureEmail []byte

type bookkeeperFixtureReceipt struct {
	AccountID        string `json:"accountId"`
	MessageID        string `json:"messageId"`
	AttachmentSHA256 string `json:"attachmentSha256"`
}

// seedBookkeeperFixture runs while bootstrap exclusively owns the mailbox store.
// The caller supplies the verified sandbox account and its private enrollment directory.
func (m management) seedBookkeeperFixture(parent context.Context, dir, account string) error {
	if !jmapIDPattern.MatchString(account) {
		return errConfiguration
	}
	expected := bookkeeperFixtureReceipt{
		AccountID: account, MessageID: bookkeeperFixtureMessageID, AttachmentSHA256: bookkeeperFixturePDFDigest,
	}
	seeded, err := readBookkeeperFixtureReceipt(dir, expected)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()

	inboxes, err := m.bookkeeperFixtureCall(ctx, account, "Mailbox/get", map[string]any{"properties": []string{"id", "role"}})
	if err != nil {
		return err
	}
	boxes, _ := inboxes["list"].([]any)
	var inbox string
	for _, item := range boxes {
		box, _ := item.(map[string]any)
		if box["role"] != "inbox" {
			continue
		}
		id, _ := box["id"].(string)
		if inbox != "" || !jmapIDPattern.MatchString(id) {
			return errConfiguration
		}
		inbox = id
	}
	if inbox == "" {
		return errConfiguration
	}

	state, existing, err := m.bookkeeperFixtureSnapshot(ctx, account)
	if err != nil {
		return err
	}
	if existing == nil {
		// Once verified, removing the message never authorizes a second import.
		if seeded {
			return errConfiguration
		}
		if err := m.importBookkeeperFixture(ctx, account, inbox, state); err != nil {
			return err
		}
		_, existing, err = m.bookkeeperFixtureSnapshot(ctx, account)
		if err != nil || existing == nil {
			return errConfiguration
		}
	}
	if err := m.verifyBookkeeperFixture(ctx, account, inbox, existing); err != nil {
		return err
	}
	if seeded {
		return nil
	}
	return writePrivateEnrollment(filepath.Join(dir, bookkeeperFixtureReceiptFile), expected, false, 0600)
}

func readBookkeeperFixtureReceipt(dir string, expected bookkeeperFixtureReceipt) (bool, error) {
	if !filepath.IsAbs(dir) {
		return false, errConfiguration
	}
	info, err := os.Lstat(filepath.Join(dir, bookkeeperFixtureReceiptFile))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return false, errConfiguration
	}
	var receipt bookkeeperFixtureReceipt
	raw, err := privateInput(dir, bookkeeperFixtureReceiptFile, 1024)
	if err != nil || json.Unmarshal(raw, &receipt) != nil || receipt != expected {
		return false, errConfiguration
	}
	return true, nil
}

func (m management) importBookkeeperFixture(ctx context.Context, account, inbox, state string) error {
	body := bytes.ReplaceAll(bookkeeperFixtureEmail, []byte("\r\n"), []byte("\n"))
	body = bytes.ReplaceAll(body, []byte("\n"), []byte("\r\n"))
	raw, err := m.bookkeeperFixtureBlob(ctx, http.MethodPost, "/jmap/upload/"+account+"/", "message/rfc822", body, 4096)
	if err != nil {
		return err
	}
	var upload struct {
		AccountID string
		BlobID    string
		Type      string
		Size      int
	}
	if json.Unmarshal(raw, &upload) != nil || upload.AccountID != account || upload.Type != "message/rfc822" ||
		upload.Size != len(body) || !validFixtureBlobID(upload.BlobID) {
		return errConfiguration
	}
	// Take a fresh read even if the import reply was lost. The state
	// precondition stops a concurrent edit and the readback decides replay.
	_, _ = m.bookkeeperFixtureCall(ctx, account, "Email/import", map[string]any{
		"ifInState": state,
		"emails": map[string]any{"receipt": map[string]any{
			"blobId": upload.BlobID, "mailboxIds": map[string]bool{inbox: true},
		}},
	})
	return nil
}

// bookkeeperFixtureSnapshot checks the complete, bounded sandbox account.
// Exact Message-ID comparison avoids depending on the full-text header index.
func (m management) bookkeeperFixtureSnapshot(ctx context.Context, account string) (string, map[string]any, error) {
	before, err := m.bookkeeperFixtureCall(ctx, account, "Email/get", map[string]any{"ids": []string{}})
	if err != nil {
		return "", nil, err
	}
	state, _ := before["state"].(string)
	if state == "" {
		return "", nil, errConfiguration
	}
	query, err := m.bookkeeperFixtureCall(ctx, account, "Email/query", map[string]any{
		"calculateTotal": true, "limit": bookkeeperFixtureInventoryLimit,
	})
	if err != nil {
		return "", nil, err
	}
	rawIDs, idsOK := query["ids"].([]any)
	if !idsOK || len(rawIDs) > bookkeeperFixtureInventoryLimit || query["total"] != float64(len(rawIDs)) {
		return "", nil, errConfiguration
	}
	requested := make(map[string]bool, len(rawIDs))
	for _, value := range rawIDs {
		id, _ := value.(string)
		if !jmapIDPattern.MatchString(id) || requested[id] {
			return "", nil, errConfiguration
		}
		requested[id] = true
	}

	result, err := m.bookkeeperFixtureCall(ctx, account, "Email/get", map[string]any{
		"ids": rawIDs, "properties": []string{"id", "messageId", "attachments", "mailboxIds"},
	})
	list, ok := result["list"].([]any)
	if err != nil || !ok || result["state"] != state || len(list) != len(requested) {
		return "", nil, errConfiguration
	}
	var match map[string]any
	for _, item := range list {
		message, _ := item.(map[string]any)
		id, _ := message["id"].(string)
		if !requested[id] {
			return "", nil, errConfiguration
		}
		delete(requested, id)
		ids, _ := message["messageId"].([]any)
		for _, messageID := range ids {
			if messageID != bookkeeperFixtureMessageID {
				continue
			}
			if len(ids) != 1 || match != nil {
				return "", nil, errConfiguration
			}
			match = message
		}
	}
	return state, match, nil
}

func (m management) verifyBookkeeperFixture(ctx context.Context, account, inbox string, message map[string]any) error {
	boxes, _ := message["mailboxIds"].(map[string]any)
	attachments, _ := message["attachments"].([]any)
	if boxes[inbox] != true || len(attachments) != 1 {
		return errConfiguration
	}
	pdf, _ := attachments[0].(map[string]any)
	blob, _ := pdf["blobId"].(string)
	if pdf["type"] != "application/pdf" || pdf["name"] != bookkeeperFixtureFilename || !validFixtureBlobID(blob) {
		return errConfiguration
	}
	path := "/jmap/download/" + account + "/" + blob + "/" + bookkeeperFixtureFilename
	body, err := m.bookkeeperFixtureBlob(ctx, http.MethodGet, path, "application/pdf", nil, 4096)
	digest := sha256.Sum256(body)
	if err != nil || hex.EncodeToString(digest[:]) != bookkeeperFixturePDFDigest {
		return errConfiguration
	}
	return nil
}

func validFixtureBlobID(id string) bool {
	return id != "" && len(id) <= 128 && strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) < 0
}

func (m management) bookkeeperFixtureCall(ctx context.Context, account, method string, args map[string]any) (map[string]any, error) {
	args["accountId"] = account
	result, err := m.callJMAP(ctx, method, bookkeeperFixtureMailCapability, args)
	if err != nil || result["accountId"] != account {
		return nil, errConfiguration
	}
	return result, nil
}

func (m management) bookkeeperFixtureBlob(ctx context.Context, method, path, mediaType string, body []byte, limit int64) ([]byte, error) {
	request, err := m.authenticatedRequest(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != nil {
		request.Header.Set("Content-Type", mediaType)
		request.Header.Set("Accept", "application/json")
	} else {
		request.Header.Set("Accept", mediaType)
	}
	response, err := m.client.Do(request)
	if err != nil {
		return nil, errConfiguration
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK && (method != http.MethodPost || response.StatusCode != http.StatusCreated) {
		return nil, fmt.Errorf("fixture blob HTTP %d: %w", response.StatusCode, errConfiguration)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errConfiguration
	}
	return data, nil
}
