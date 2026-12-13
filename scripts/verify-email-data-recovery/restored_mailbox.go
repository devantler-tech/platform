package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

var recoveryAdminPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// readRestoredMailbox runs only against a private loopback listener. The runner
// passes the disposable recovery password on stdin and receives a fixed verdict.
func readRestoredMailbox(ctx context.Context, endpoint string, input io.Reader, output io.Writer) int {
	password, err := io.ReadAll(io.LimitReader(input, 65))
	defer clear(password)
	if err != nil || !recoveryAdminPattern.Match(password) {
		_, _ = fmt.Fprintln(output, "RECOVERY_MAIL=REFUSED stage=credential")
		return 2
	}
	client, err := newCopyMailboxClient(endpoint, string(password))
	if err != nil {
		_, _ = fmt.Fprintln(output, "RECOVERY_MAIL=REFUSED stage=endpoint")
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if status, err := readerHealth(ctx, client); err == nil && status == http.StatusOK {
			break
		}
		select {
		case <-ctx.Done():
			_, _ = fmt.Fprintln(output, "RECOVERY_MAIL=REFUSED stage=ready")
			return 2
		case <-ticker.C:
		}
	}
	if err := client.session(ctx); err != nil {
		_, _ = fmt.Fprintln(output, "RECOVERY_MAIL=REFUSED stage=session")
		return 2
	}
	if err := client.readArchivedMessage(ctx); err != nil {
		_, _ = fmt.Fprintln(output, "RECOVERY_MAIL=REFUSED stage=message")
		return 2
	}
	if _, err := fmt.Fprintln(output, "RECOVERY_MAIL=MAILBOX_READ"); err != nil {
		return 2
	}
	return 0
}

// readArchivedMessage reads an existing message from the company mailbox.
// A bounded query lets large mailboxes prove readback without a full census.
func (c *mailboxClient) readArchivedMessage(ctx context.Context) error {
	refused := errors.New("restored-message")
	page, err := c.call(ctx, "Email/query", object{
		"sort":           []any{object{"property": "receivedAt", "isAscending": false}},
		"calculateTotal": true, "limit": contentMessages, "position": 0,
	})
	if err != nil {
		return err
	}
	total, err := queryTotal(page)
	if err != nil || total == 0 {
		return refused
	}
	ids := page["ids"].([]any)
	if len(ids) != min(total, contentMessages) {
		return refused
	}
	result, err := c.call(ctx, "Email/get", object{"ids": ids, "properties": []any{"id", "blobId", "size"}})
	if err != nil {
		return err
	}
	list := items(result, "list")
	if len(list) != len(ids) || !noneMissing(result) {
		return refused
	}
	messages := make(map[string]object, len(list))
	for _, entry := range list {
		id := text(entry, "id")
		if !mailboxIDPattern.MatchString(id) || messages[id] != nil {
			return refused
		}
		messages[id] = entry
	}
	var blob string
	var length int
	for _, value := range ids {
		id, _ := value.(string)
		entry := messages[id]
		if entry == nil {
			return refused
		}
		delete(messages, id)
		size, known := entry["size"].(float64)
		if !known || size < 1 || size != float64(int64(size)) {
			return refused
		}
		if length == 0 && size <= 4<<20 {
			blob, length = text(entry, "blobId"), int(size)
		}
	}
	if !mailboxIDPattern.MatchString(blob) {
		return refused
	}
	data, err := c.request(ctx, http.MethodGet,
		"/jmap/download/"+c.account+"/"+blob+"/message?accept=application%2Foctet-stream", "", nil)
	if err != nil || len(data) != length {
		return refused
	}
	return nil
}
