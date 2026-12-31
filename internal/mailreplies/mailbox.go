package mailreplies

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	folderAnswered = "Answered by agent"
	folderBlock    = "To block"

	pageSize = 50 // How many mails are read at a time.

	markAnswered = "agent_answered" // Set before sending, so that no mail is answered twice.
	markBlock    = "agent_block"
	markLeft     = "agent_left"
	markReply    = "agent_reply" // On the agent's own replies.
)

// errMailbox carries no detail, because a detail could name a person.
var errMailbox = errors.New("the mail server gave no usable answer")

var errChanged = errors.New("the mailbox changed")

type mailbox struct {
	url, user, password string
	http                *http.Client

	account    string
	folders    map[string]string // by role, or by name for the two folders above
	identities map[string]string // identity id by own address
	own        map[string]bool
}

func (b *mailbox) request(ctx context.Context, method, path string, body, result any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return errMailbox
	}
	request, err := http.NewRequestWithContext(ctx, method, b.url+path, bytes.NewReader(encoded))
	if err != nil {
		return errMailbox
	}
	request.SetBasicAuth(b.user, b.password)
	request.Header.Set("Content-Type", "application/json")
	response, err := b.http.Do(request)
	if err != nil {
		return errMailbox
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 32<<20)).Decode(result) != nil {
		return errMailbox
	}
	return nil
}

// call runs one JMAP method. A later call may follow it in the server's answer; only the first is read.
func (b *mailbox) call(ctx context.Context, method string, arguments map[string]any, result any) error {
	arguments["accountId"] = b.account
	var response struct {
		Responses [][]json.RawMessage `json:"methodResponses"`
	}
	if err := b.request(ctx, http.MethodPost, "/jmap", map[string]any{
		"using":       []string{"urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail", "urn:ietf:params:jmap:submission"},
		"methodCalls": []any{[]any{method, arguments, "0"}},
	}, &response); err != nil {
		return err
	}
	if len(response.Responses) == 0 || len(response.Responses[0]) != 3 {
		return errMailbox
	}
	var name string
	if json.Unmarshal(response.Responses[0][0], &name) != nil {
		return errMailbox
	}
	if name == "error" && bytes.Contains(response.Responses[0][1], []byte(`"stateMismatch"`)) {
		return errChanged
	}
	if name != method || json.Unmarshal(response.Responses[0][1], result) != nil {
		return errMailbox
	}
	return nil
}

func (b *mailbox) open(ctx context.Context) error {
	var session struct {
		Primary map[string]string `json:"primaryAccounts"`
	}
	if err := b.request(ctx, http.MethodGet, "/jmap/session", nil, &session); err != nil {
		return err
	}
	if b.account = session.Primary["urn:ietf:params:jmap:mail"]; b.account == "" {
		return errMailbox
	}
	var folders struct {
		List []struct{ ID, Name, Role string } `json:"list"`
	}
	if err := b.call(ctx, "Mailbox/get", map[string]any{"properties": []string{"id", "name", "role"}}, &folders); err != nil {
		return err
	}
	b.folders = map[string]string{}
	for _, folder := range folders.List {
		if folder.Role != "" {
			b.folders[folder.Role] = folder.ID
		} else if folder.Name == folderAnswered || folder.Name == folderBlock {
			b.folders[folder.Name] = folder.ID
		}
	}
	if b.folders["inbox"] == "" || b.folders["sent"] == "" || b.folders["drafts"] == "" {
		return errMailbox
	}
	var identities struct {
		List []struct{ ID, Email string } `json:"list"`
	}
	if err := b.call(ctx, "Identity/get", map[string]any{"properties": []string{"id", "email"}}, &identities); err != nil {
		return err
	}
	b.identities, b.own = map[string]string{}, map[string]bool{}
	for _, identity := range identities.List {
		email := strings.ToLower(identity.Email)
		b.identities[email], b.own[email] = identity.ID, true
	}
	if len(b.own) == 0 {
		return errMailbox
	}
	return nil
}

func (b *mailbox) query(ctx context.Context, conditions []any, position, limit int) ([]string, error) {
	var found struct {
		IDs []string `json:"ids"`
	}
	err := b.call(ctx, "Email/query", map[string]any{
		"filter": map[string]any{"operator": "AND", "conditions": conditions},
		"sort":   []any{map[string]any{"property": "receivedAt", "isAscending": true}}, "position": position, "limit": limit,
	}, &found)
	return found.IDs, err
}

// waiting goes through the mail in the inbox that is old enough, not too old and not yet handled. It lists
// all of it first, because a mark set on the way takes a mail off the list and would shift the pages.
func (b *mailbox) waiting(ctx context.Context, now time.Time) iter.Seq2[message, error] {
	return func(yield func(message, error) bool) {
		ids, err := b.waitingIDs(ctx, now)
		if err != nil {
			yield(message{}, err)
			return
		}
		for page := range slices.Chunk(ids, pageSize) {
			mails, err := b.read(ctx, page)
			if err != nil {
				yield(message{}, err)
				return
			}
			for _, m := range mails {
				if !yield(m, nil) {
					return
				}
			}
		}
	}
}

func (b *mailbox) waitingIDs(ctx context.Context, now time.Time) ([]string, error) {
	conditions := []any{map[string]any{
		"inMailbox": b.folders["inbox"],
		"after":     now.Add(-forgottenAfter).UTC().Format(time.RFC3339), "before": now.Add(-unansweredFor).UTC().Format(time.RFC3339),
	}}
	for _, mark := range []string{"$answered", "$draft", "$junk", markAnswered, markBlock, markLeft} {
		conditions = append(conditions, map[string]any{"notKeyword": mark})
	}
	var all []string
	for {
		// The server may give fewer than asked for, so only an empty page is the end.
		ids, err := b.query(ctx, conditions, len(all), pageSize)
		if err != nil || len(ids) == 0 {
			return all, err
		}
		all = append(all, ids...)
	}
}

func (b *mailbox) read(ctx context.Context, ids []string) ([]message, error) {
	var mails struct {
		List []message `json:"list"`
	}
	err := b.call(ctx, "Email/get", map[string]any{
		"ids": ids, "fetchTextBodyValues": true, "maxBodyValueBytes": 4 * maxMailText,
		"properties": []string{"id", "threadId", "mailboxIds", "keywords", "receivedAt", "from", "replyTo", "to", "subject", "messageId",
			"references", "textBody", "bodyValues", "header:Authentication-Results:all", "header:Return-Path:all", "header:List-Id:all",
			"header:List-Unsubscribe:all", "header:Precedence:all", "header:Auto-Submitted:all", "header:Feedback-ID:all"},
	}, &mails)
	return mails.List, err
}

// last says whether the mail is still the last word in its conversation, with no draft and no earlier
// reply of the agent's in it. It also returns the mailbox state from before it looked, so that a mail
// arriving in between counts as a change.
func (b *mailbox) last(ctx context.Context, m message) (bool, string, error) {
	var before struct {
		State string `json:"state"`
	}
	if err := b.call(ctx, "Email/get", map[string]any{"ids": []string{}, "properties": []string{"id"}}, &before); err != nil {
		return false, "", err
	}
	var threads struct {
		List []struct {
			IDs []string `json:"emailIds"`
		} `json:"list"`
	}
	if err := b.call(ctx, "Thread/get", map[string]any{"ids": []string{m.ThreadID}}, &threads); err != nil {
		return false, "", err
	}
	if len(threads.List) != 1 || !slices.Contains(threads.List[0].IDs, m.ID) {
		return false, "", nil
	}
	var mails struct {
		List []message `json:"list"`
	}
	if err := b.call(ctx, "Email/get", map[string]any{
		"ids": threads.List[0].IDs, "properties": []string{"id", "keywords", "mailboxIds", "receivedAt"},
	}, &mails); err != nil {
		return false, "", err
	}
	present := false
	for _, other := range mails.List {
		if other.ID == m.ID {
			present = other.MailboxIDs[b.folders["inbox"]] && !other.Keywords["$answered"] && !other.Keywords[markAnswered]
			continue
		}
		if other.ReceivedAt.After(m.ReceivedAt) || other.Keywords["$draft"] || other.Keywords[markReply] {
			return false, "", nil
		}
	}
	return present && before.State != "", before.State, nil
}

func (b *mailbox) answeredLately(ctx context.Context, email string, now time.Time) (bool, error) {
	ids, err := b.query(ctx, []any{
		map[string]any{"to": email, "after": now.Add(-senderPause).UTC().Format(time.RFC3339)},
		map[string]any{"hasKeyword": markReply},
	}, 0, 1)
	return len(ids) > 0, err
}

func (b *mailbox) set(ctx context.Context, kind string, arguments map[string]any) (map[string]struct{ ID string }, error) {
	var done struct {
		Created    map[string]struct{ ID string } `json:"created"`
		NotCreated map[string]any                 `json:"notCreated"`
		NotUpdated map[string]any                 `json:"notUpdated"`
	}
	if err := b.call(ctx, kind+"/set", arguments, &done); err != nil {
		return nil, err
	}
	if len(done.NotCreated)+len(done.NotUpdated) > 0 {
		return nil, errMailbox
	}
	return done.Created, nil
}

func (b *mailbox) folder(ctx context.Context, name string) (string, error) {
	if b.folders[name] == "" {
		made, err := b.set(ctx, "Mailbox", map[string]any{"create": map[string]any{"new": map[string]any{"name": name, "isSubscribed": true}}})
		if err != nil || made["new"].ID == "" {
			return "", errMailbox
		}
		b.folders[name] = made["new"].ID
	}
	return b.folders[name], nil
}

// mark adds a keyword and, when named, a folder. The mail also stays in the inbox, so a wrong verdict
// hides nothing.
func (b *mailbox) mark(ctx context.Context, id, keyword, folder string) error {
	patch := map[string]any{"keywords/" + keyword: true}
	if folder != "" {
		into, err := b.folder(ctx, folder)
		if err != nil {
			return err
		}
		patch["mailboxIds/"+into] = true
	}
	_, err := b.set(ctx, "Email", map[string]any{"update": map[string]any{id: patch}})
	return err
}

// draft writes the reply without sending it, and nothing if the mailbox changed since the given state.
func (b *mailbox) draft(ctx context.Context, m message, name, body, state string) (string, error) {
	from, to := addressed(m, b.own), sender(m)
	made, err := b.set(ctx, "Email", map[string]any{"ifInState": state, "create": map[string]any{"reply": map[string]any{
		"mailboxIds": map[string]bool{b.folders["drafts"]: true},
		"keywords":   map[string]bool{"$draft": true, "$seen": true, markReply: true},
		"from":       []address{{Name: name, Email: from}}, "to": []address{{Email: to}},
		"subject": replySubject(m.Subject), "inReplyTo": m.MessageID, "references": append(slices.Clone(m.References), m.MessageID...),
		"header:Auto-Submitted:asText": "auto-replied",
		"bodyValues":                   map[string]any{"text": map[string]string{"value": body}},
		"textBody":                     []any{map[string]string{"partId": "text", "type": "text/plain"}},
	}}})
	if err != nil {
		return "", err
	}
	if made["reply"].ID == "" {
		return "", errMailbox
	}
	return made["reply"].ID, nil
}

// submit sends a draft to the sender alone. If the server refuses it, the draft stays for the maintainer,
// and a conversation with a draft is never answered again.
func (b *mailbox) submit(ctx context.Context, m message, draft string) error {
	from, to := addressed(m, b.own), sender(m)
	sent, err := b.set(ctx, "EmailSubmission", map[string]any{
		"create": map[string]any{"send": map[string]any{
			"identityId": b.identities[from], "emailId": draft,
			"envelope": map[string]any{"mailFrom": address{Email: from}, "rcptTo": []address{{Email: to}}},
		}},
		"onSuccessUpdateEmail": map[string]any{"#send": map[string]any{
			"keywords/$draft": nil, "mailboxIds/" + b.folders["drafts"]: nil, "mailboxIds/" + b.folders["sent"]: true,
		}},
	})
	if err != nil || sent["send"].ID == "" {
		return errMailbox
	}
	return nil
}
