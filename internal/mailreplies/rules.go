// Package mailreplies answers mail the maintainer has not answered for a week.
//
// Every mail is written by a stranger and may be an attack. So the work is split: this package holds
// the mailbox sign-in and follows fixed rules, and an agent without tools, sign-ins or memory reads one
// mail at a time and returns one verdict. Nothing in a mail or a verdict can choose the recipient, add
// a link or a number, or make this package do anything but answer the sender, mark the mail or leave it.
package mailreplies

import (
	"html"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	unansweredFor  = 7 * 24 * time.Hour
	forgottenAfter = 21 * 24 * time.Hour // Older mail stays with the maintainer, also on the first run.
	senderPause    = 30 * 24 * time.Hour
	maxJudged      = 20
	maxReplies     = 5
	maxMailText    = 12000
)

type address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

type bodyPart struct {
	PartID string `json:"partId"`
	Type   string `json:"type"`
}

type bodyValue struct {
	Value string `json:"value"`
}

type message struct {
	ID         string               `json:"id"`
	ThreadID   string               `json:"threadId"`
	MailboxIDs map[string]bool      `json:"mailboxIds"`
	Keywords   map[string]bool      `json:"keywords"`
	ReceivedAt time.Time            `json:"receivedAt"`
	From       []address            `json:"from"`
	ReplyTo    []address            `json:"replyTo"`
	To         []address            `json:"to"`
	Subject    string               `json:"subject"`
	MessageID  []string             `json:"messageId"`
	References []string             `json:"references"`
	TextBody   []bodyPart           `json:"textBody"`
	BodyValues map[string]bodyValue `json:"bodyValues"`

	AuthResults   []string `json:"header:Authentication-Results:all"`
	ReturnPath    []string `json:"header:Return-Path:all"`
	ListID        []string `json:"header:List-Id:all"`
	Unsubscribe   []string `json:"header:List-Unsubscribe:all"`
	Precedence    []string `json:"header:Precedence:all"`
	AutoSubmitted []string `json:"header:Auto-Submitted:all"`
	FeedbackID    []string `json:"header:Feedback-ID:all"`
}

var (
	robotName  = regexp.MustCompile(`(?i)^(no-?_?reply|do-?_?not-?_?reply|mailer-daemon|postmaster|bounces?|notifications?|newsletter|alerts?)([.+_-].*)?$`)
	htmlHidden = regexp.MustCompile(`(?is)<(script|style|head|title)\b.*?</(script|style|head|title)\s*>|<!--.*?-->`)
	htmlTag    = regexp.MustCompile(`(?s)<[^>]*>`)
	linkLike   = regexp.MustCompile(`(?i)://|\bmailto:|[\p{L}\p{M}-][.\x{2024}\x{3002}\x{FF0E}\x{FF61}]\p{L}`) // Any dot inside a word can be a domain.
	saysAI     = regexp.MustCompile(`\bAI\b`)
)

// sender returns the one address in From. The part before the @ stays as written, because a server may
// tell Alice from alice.
func sender(m message) string {
	if len(m.From) != 1 {
		return ""
	}
	parsed, err := mail.ParseAddress("<" + m.From[0].Email + ">")
	if err != nil || strings.ContainsAny(parsed.Address, " \t\r\n\"<>,;") || strings.Count(parsed.Address, "@") != 1 {
		return ""
	}
	local, domain, _ := strings.Cut(parsed.Address, "@")
	return local + "@" + strings.ToLower(domain)
}

// authenticated says whether our own server found that the mail really comes from the domain in From.
// Only the first header counts: the server puts its own above whatever the sender wrote.
func authenticated(m message, server string) bool {
	from := sender(m)
	if from == "" || server == "" || len(m.AuthResults) == 0 {
		return false
	}
	results := strings.Split(m.AuthResults[0], ";")
	if name := strings.Fields(results[0]); len(name) == 0 || !strings.EqualFold(name[0], server) {
		return false
	}
	// Only an odd sender address can bring a quote in here, and with it a result of the sender's own.
	if strings.Contains(m.AuthResults[0], `"`) {
		return false
	}
	domain, passed := from[strings.IndexByte(from, '@')+1:], false
	for _, result := range results[1:] {
		fields := strings.Fields(strings.ToLower(result))
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "dmarc=") {
			continue
		}
		if passed || fields[0] != "dmarc=pass" {
			return false
		}
		for _, field := range fields[1:] {
			if field == "header.from="+domain {
				passed = true
			}
		}
	}
	return passed
}

// automated says whether a program sent the mail. Answering one makes loops and confirms the address.
func automated(m message) bool {
	if len(m.ListID)+len(m.Unsubscribe)+len(m.Precedence)+len(m.FeedbackID) > 0 {
		return true
	}
	for _, value := range m.AutoSubmitted {
		if !strings.EqualFold(strings.TrimSpace(value), "no") {
			return true
		}
	}
	for _, value := range m.ReturnPath {
		if strings.TrimSpace(value) == "<>" {
			return true
		}
	}
	local, _, _ := strings.Cut(sender(m), "@")
	return robotName.MatchString(local)
}

// answerable holds every fixed condition for a reply. The agent's verdict can only take one away.
func answerable(m message, own map[string]bool, server string) bool {
	from := sender(m)
	if from == "" || own[strings.ToLower(from)] || automated(m) || !authenticated(m, server) || len(m.MessageID) != 1 {
		return false
	}
	// An answer that would go somewhere else than to the proven sender is a common trick.
	for _, reply := range m.ReplyTo {
		if !strings.EqualFold(reply.Email, from) {
			return false
		}
	}
	return addressed(m, own) != ""
}

// addressed returns the maintainer's own address the mail names in To. A copy asks for no answer.
func addressed(m message, own map[string]bool) string {
	for _, to := range m.To {
		if email := strings.ToLower(to.Email); own[email] {
			return email
		}
	}
	return ""
}

// text returns what the agent gets to read: plain text, bounded, without invisible characters.
func text(m message) string {
	var all strings.Builder
	for _, part := range m.TextBody {
		value := m.BodyValues[part.PartID].Value
		if part.Type == "text/html" {
			value = html.UnescapeString(htmlTag.ReplaceAllString(htmlHidden.ReplaceAllString(value, " "), " "))
		}
		all.WriteString(value + "\n")
	}
	return clip(visible(all.String()), maxMailText)
}

func visible(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		if r == '\t' || r == '\r' {
			return ' '
		}
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s))
}

func clip(s string, limit int) string {
	if runes := []rune(s); len(runes) > limit {
		return string(runes[:limit])
	}
	return s
}

// harmless is the last check on words the agent wrote. No digit means no price, date, phone number,
// account or code; no link and no address means nothing to click and nobody else to write to.
func harmless(s string, limit int) bool {
	if s == "" || s != visible(s) || utf8.RuneCountInString(s) > limit || linkLike.MatchString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsNumber(r) || unicode.Is(unicode.Sc, r) || strings.ContainsRune("@<>[]{}\\`", r) {
			return false
		}
	}
	for _, word := range strings.Fields(s) {
		if utf8.RuneCountInString(word) > 40 {
			return false
		}
	}
	return true
}

// compose returns the whole reply, or "" when the agent's words may not be sent. The agent words the
// opening itself. One that does not say who writes, and for whom, is replaced. The last line is fixed.
func compose(v verdict, name string) string {
	opening, reply := strings.TrimSpace(v.Opening), strings.TrimSpace(v.Reply)
	if !harmless(reply, 1500) {
		return ""
	}
	standard := "Hi,\n\n" + name + " is away at the moment. I am an autonomous AI agent helping out in the meantime, because you " +
		"still deserve an answer when " + name + " is too busy to write one. " + name + " will read this, and will get back to you if needed, when able."
	footer := "-- \nWritten and sent by an autonomous AI agent on behalf of " + name + ". It cannot make agreements."
	if v.Language == "da" {
		standard = "Hej,\n\n" + name + " er ikke ved tasterne lige nu. Jeg er en selvstændig AI-agent, der hjælper til imens, for du " +
			"fortjener et svar, også når " + name + " har for travlt. " + name + " læser dette og vender tilbage, hvis der er brug for det, så snart det er muligt."
		footer = "-- \nSkrevet og sendt af en selvstændig AI-agent på vegne af " + name + ". Den kan ikke indgå aftaler."
	}
	if !harmless(opening, 700) || !strings.Contains(opening, name) || !saysAI.MatchString(opening) {
		opening = standard
	}
	return opening + "\n\n" + reply + "\n\n" + footer + "\n"
}

func replySubject(s string) string {
	s = clip(strings.Join(strings.Fields(visible(s)), " "), 150)
	if len(s) >= 3 && strings.EqualFold(s[:3], "re:") {
		return s
	}
	return "Re: " + s
}
