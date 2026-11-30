package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
)

// contentFields are what a message is compared by. Its identity is its blob, which
// names the stored document and its bytes.
var contentFields = []string{"thread", "mailboxes", "keywords", "received", "size", "message_id", "bytes"}

// messageMark holds only hashes: of the message's id, and of each compared field. The
// bytes of a message that was not read stay empty.
type messageMark struct {
	id     [32]byte
	fields [7][32]byte
}

// storeContents is every message of an account, by the hash of its blob's id.
type storeContents map[[32]byte]messageMark

// contentsRefusal names what could not be read, and how, from a fixed set of words.
type contentsRefusal struct{ step, kind string }

func (r contentsRefusal) Error() string { return "contents-read-" + r.step + "-" + r.kind }

func refusedContents(step string, err error) error {
	kind := "shape"
	var status mailboxHTTPStatus
	switch {
	case errors.Is(err, errMailboxTimeout):
		kind = "timeout"
	case errors.Is(err, errMailboxTransport), errors.Is(err, errMailboxCut):
		kind = "transport"
	case errors.Is(err, errMailboxResponse):
		kind = "limit"
	case errors.Is(err, errMailboxMethod):
		kind = "method"
	case errors.As(err, &status):
		kind = "status"
		if status == http.StatusTooManyRequests || status == http.StatusRequestEntityTooLarge {
			kind = "limit"
		}
	}
	return contentsRefusal{step, kind}
}

// takeContents reports a read that was refused as its step and kind.
func (d *recoveryDriver) takeContents(ctx context.Context, store string, c *mailboxClient) (storeContents, error) {
	d.stage = store + "-contents"
	contents, err := c.contents(ctx)
	var refusal contentsRefusal
	if errors.As(err, &refusal) {
		d.stage = store + "-" + refusal.Error()
	}
	return contents, err
}

// contents reads every message's identity, folders, flags and size, and the bytes of the
// newest. stalwart-migrate itself compares the bytes of all of them.
func (c *mailboxClient) contents(ctx context.Context) (storeContents, error) {
	var messages []object
	for total := 1; len(messages) < total; {
		page, err := c.call(ctx, "Email/query", object{"sort": []any{object{"property": "receivedAt", "isAscending": false}}, "calculateTotal": true, "position": len(messages), "limit": calendarPage})
		if err == nil {
			total, err = queryTotal(page)
		}
		if err != nil {
			return nil, refusedContents("query", err)
		}
		result, err := c.call(ctx, "Email/get", object{"ids": page["ids"], "properties": []any{"id", "blobId", "threadId", "mailboxIds", "keywords", "receivedAt", "size", "messageId"}})
		if err != nil {
			return nil, refusedContents("get", err)
		}
		list := items(result, "list")
		if ids, _ := page["ids"].([]any); len(list) == 0 || len(list) != len(ids) || !noneMissing(result) {
			return nil, refusedContents("get", errors.New("shape"))
		}
		messages = append(messages, list...)
	}
	slices.SortFunc(messages, func(a, b object) int {
		return strings.Compare(text(b, "receivedAt")+text(b, "id"), text(a, "receivedAt")+text(a, "id"))
	})
	contents, read := storeContents{}, 0
	for _, message := range messages {
		blob := text(message, "blobId")
		key := sha256.Sum256([]byte(blob))
		if _, repeated := contents[key]; repeated || !mailboxIDPattern.MatchString(blob) || text(message, "id") == "" {
			return nil, refusedContents("get", errors.New("shape"))
		}
		mark := messageMark{id: sha256.Sum256([]byte(text(message, "id")))}
		for n, value := range []any{message["threadId"], message["mailboxIds"], comparedKeywords(message), message["receivedAt"], message["size"], message["messageId"]} {
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, refusedContents("get", err)
			}
			mark.fields[n] = sha256.Sum256(encoded)
		}
		// The client accepts an answer of at most 4 MiB.
		if size, stated := message["size"].(float64); read < contentMessages && stated && size <= 4<<20 {
			bytes, err := c.request(ctx, http.MethodGet, "/jmap/download/"+c.account+"/"+blob+"/message?accept=application%2Foctet-stream", "", nil)
			if err == nil && len(bytes) == 0 {
				err = errors.New("shape")
			}
			if err != nil {
				return nil, refusedContents("download", err)
			}
			mark.fields[6] = sha256.Sum256(bytes)
			read++
		}
		contents[key] = mark
	}
	if read == 0 {
		return nil, refusedContents("download", errors.New("shape"))
	}
	return contents, nil
}

// comparedKeywords leaves out what 1.2 adds to every message, and takes the case of 1.x:
// it stores a keyword in ASCII lower case (Keyword::other and the names of the mail flag
// bits, crates/types/src/keyword.rs), where 0.16 keeps the case it was given.
func comparedKeywords(message object) object {
	compared := object{}
	for keyword, value := range child(message, "keywords") {
		lower := strings.Map(func(r rune) rune {
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			return r
		}, keyword)
		if lower != "$hasattachment" && lower != "$hasnoattachment" {
			compared[lower] = value
		}
	}
	return compared
}

// compare counts how the messages of a migrated store differ. It tells only how many.
func (before storeContents) compare(after storeContents) (counts []int, equal bool) {
	var missing, added, blob int
	fields := make([]int, len(contentFields))
	unmatched := map[[32]byte]bool{}
	for key, mark := range before {
		if _, found := after[key]; !found {
			unmatched[mark.id] = true
		}
	}
	for key, mark := range after {
		was, found := before[key]
		switch {
		case found:
			for n := range fields {
				if was.fields[n] != mark.fields[n] {
					fields[n]++
				}
			}
			if was.id != mark.id && was.fields[0] == mark.fields[0] {
				fields[0]++
			}
		case unmatched[mark.id]:
			delete(unmatched, mark.id)
			blob++
		default:
			added++
		}
	}
	missing = len(unmatched)
	counts = append([]int{len(before), missing, added, blob}, fields...)
	return counts, !slices.ContainsFunc(counts[1:], func(n int) bool { return n != 0 })
}

// reportDifferences adds the counts that a verdict may carry. The log is public, so the
// number of messages is not one of them, and 1000 means that many or more.
func (r *rehearsalReport) reportDifferences(counts []int) {
	names := []string{"contents_missing", "contents_added", "differ_blob"}
	for _, field := range contentFields {
		names = append(names, "differ_"+field)
	}
	for n, name := range names {
		r.add(name, min(counts[n+1], 1000))
	}
}
