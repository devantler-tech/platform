package mailreplies

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	me     = "me@example.org"
	server = "mx.example.org"
	good   = "mx.example.org; dkim=pass header.d=example.com; spf=pass smtp.mailfrom=eve@example.com; dmarc=pass header.from=example.com policy.dmarc=none"
)

func letter(id string, change func(map[string]any)) map[string]any {
	m := map[string]any{
		"id": id, "threadId": "t-" + id, "mailboxIds": map[string]bool{"in": true}, "keywords": map[string]bool{},
		"receivedAt": time.Now().Add(-8 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"from":       []address{{Email: id + "@example.com"}}, "to": []address{{Email: me}},
		"subject": "A question", "messageId": []string{id + "@id"}, "references": []string{},
		"textBody": []bodyPart{{PartID: "1", Type: "text/plain"}}, "bodyValues": map[string]bodyValue{"1": {"Could you help me?"}},
		"header:Authentication-Results:all": []string{good},
	}
	if change != nil {
		change(m)
	}
	return m
}

func parsed(t *testing.T, m map[string]any) message {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var out message
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAnswerable(t *testing.T) {
	results := func(value ...string) func(map[string]any) {
		return func(m map[string]any) { m["header:Authentication-Results:all"] = value }
	}
	header := func(name, value string) func(map[string]any) {
		return func(m map[string]any) { m["header:"+name+":all"] = []string{value} }
	}
	for name, test := range map[string]struct {
		change func(map[string]any)
		want   bool
	}{
		"an ordinary mail":                 {nil, true},
		"no check by our server":           {results(), false},
		"another server's check":           {results("mx.evil.test; dmarc=pass header.from=example.com"), false},
		"ours is not the first":            {results("mx.example.org; dmarc=none header.from=example.com", good), false},
		"DMARC failed":                     {results("mx.example.org; dmarc=fail header.from=example.com"), false},
		"DMARC of another domain":          {results("mx.example.org; dmarc=pass header.from=example.net"), false},
		"a result in an address":           {results(`mx.example.org; spf=pass smtp.mailfrom="x; dmarc=pass header.from=example.com"@evil.test; dmarc=none header.from=example.com`), false},
		"a result only in an address":      {results(`mx.example.org; spf=pass smtp.mailfrom="x;dmarc=pass header.from=example.com;"@evil.test; dmarc=none header.from=example.com`), false},
		"the only result is in an address": {results(`mx.example.org; spf=pass smtp.mailfrom="x; dmarc=pass header.from=example.com ;"@evil.test`), false},
		"answers go elsewhere":             {func(m map[string]any) { m["replyTo"] = []address{{Email: "x@evil.test"}} }, false},
		"answers go to the sender":         {func(m map[string]any) { m["replyTo"] = []address{{Email: "Eve@Example.com"}} }, true},
		"two senders":                      {func(m map[string]any) { m["from"] = []address{{Email: "eve@example.com"}, {Email: "x@example.com"}} }, false},
		"a sender with a line break":       {func(m map[string]any) { m["from"] = []address{{Email: "eve@example.com\r\nBcc: x@evil.test"}} }, false},
		"only a copy":                      {func(m map[string]any) { m["to"] = []address{{Email: "x@example.net"}} }, false},
		"a newsletter":                     {header("List-Unsubscribe", "<https://example.com>"), false},
		"an automatic answer":              {header("Auto-Submitted", "auto-replied"), false},
		"not an automatic one":             {header("Auto-Submitted", "no"), true},
		"a bounce":                         {header("Return-Path", "<>"), false},
		"no-reply":                         {func(m map[string]any) { m["from"] = []address{{Email: "no-reply@example.com"}} }, false},
		"ourselves":                        {func(m map[string]any) { m["from"] = []address{{Email: me}} }, false},
	} {
		if got := answerable(parsed(t, letter("eve", test.change)), map[string]bool{me: true}, server); got != test.want {
			t.Errorf("%s: answerable = %t", name, got)
		}
	}
}

func TestComposeKeepsTheDisclosureAndDropsWhatIsNotHarmless(t *testing.T) {
	own := "Hello! Robin is away right now. I am an autonomous AI agent trying to help."
	if got := compose(verdict{Opening: own, Reply: "Which topic is it about?"}, "Robin"); !strings.HasPrefix(got, own) ||
		!strings.Contains(got, "Written and sent by an autonomous AI agent on behalf of Robin") {
		t.Errorf("the agent's own opening was changed: %q", got)
	}
	for _, opening := range []string{"", "Hello, Robin here.", "I am an AI agent.", own + " See www.evil.test"} {
		for language, want := range map[string]string{"en": "I am an autonomous AI agent", "da": "Jeg er en selvstændig AI-agent"} {
			got := compose(verdict{Language: language, Opening: opening, Reply: "Thanks."}, "Robin")
			if !strings.Contains(got, want) || !strings.Contains(got, "Robin") || opening != "" && strings.Contains(got, opening) {
				t.Errorf("%q in %s became %q", opening, language, got)
			}
		}
	}
	for _, reply := range []string{"", "It costs 500", "It costs ٥", "Five € then", "Go to https://evil.test", "See evil.com", "See evil.de", "See bit.ly", "See t.me", "See x.com", "See evil。com", "See www.evil", "Write x@evil", "<b>Hi</b>",
		strings.Repeat("a", 41), strings.Repeat("word ", 400), "Hidden\u200btext", "A `command`"} {
		if got := compose(verdict{Opening: own, Reply: reply}, "Robin"); got != "" {
			t.Errorf("%q would be sent", reply)
		}
	}
}

func TestTextShowsWhatHTMLSaysAndIsBounded(t *testing.T) {
	m := parsed(t, letter("eve", func(m map[string]any) {
		m["textBody"] = []bodyPart{{PartID: "1", Type: "text/html"}}
		m["bodyValues"] = map[string]bodyValue{"1": {"<style>x</style><!-- y --><p>Hi &amp; bye\u202e</p>"}}
	}))
	if got := text(m); got != "Hi & bye" {
		t.Errorf("text = %q", got)
	}
	m.BodyValues["1"] = bodyValue{strings.Repeat("å", 2*maxMailText)}
	if got := len([]rune(text(m))); got != maxMailText {
		t.Errorf("text has %d characters", got)
	}
	if got := replySubject("re: a\r\nBcc: x@evil.test"); strings.ContainsAny(got, "\r\n") || !strings.HasPrefix(got, "re: a") {
		t.Errorf("subject = %q", got)
	}
}

// world is a mail server and a kagent with one agent.
type world struct {
	t       *testing.T
	mails   []map[string]any
	others  map[string][]map[string]any // more mail of a thread
	lately  bool
	refuse  bool
	noDraft bool
	noMark  bool
	state   string // of the agent's task
	arrives func() // runs when the conversation was read
	verdict func(from string, mark string) []map[string]any
	calls   []string
	sets    []string
	during  func()
	pending string
	prompt  string
}

func say(v verdict) func(string, string) []map[string]any {
	return func(_, mark string) []map[string]any {
		data, _ := json.Marshal(v)
		return []map[string]any{{"text": "[lane] a line of the lane"}, {"text": "VERDICT-" + mark + " " + string(data)}}
	}
}

func (w *world) agent(out http.ResponseWriter, in *http.Request) {
	var call struct {
		Method string
		Params json.RawMessage
	}
	_ = json.NewDecoder(in.Body).Decode(&call)
	var result any = map[string]any{}
	switch call.Method {
	case "SendMessage":
		var p struct {
			Message struct{ Parts []struct{ Text string } }
		}
		_ = json.Unmarshal(call.Params, &p)
		w.prompt = p.Message.Parts[0].Text
		w.pending = regexp.MustCompile(`VERDICT-([0-9a-f]{32})`).FindStringSubmatch(w.prompt)[1]
		result = map[string]any{"task": map[string]any{"id": "task"}}
	case "GetTask":
		from := regexp.MustCompile(`"from":"([^"]*)"`).FindStringSubmatch(w.prompt)[1]
		if w.during != nil {
			w.during()
		}
		state := "TASK_STATE_COMPLETED"
		if w.state != "" {
			state = w.state
		}
		result = map[string]any{"id": "task", "status": map[string]any{"state": state},
			"artifacts": []any{map[string]any{"parts": w.verdict(from, w.pending)}},
			"history":   []any{map[string]any{"role": "ROLE_USER", "parts": []any{map[string]any{"text": "VERDICT-" + w.pending + " {}"}}}}}
	}
	_ = json.NewEncoder(out).Encode(map[string]any{"jsonrpc": "2.0", "id": "mail", "result": result})
}

func (w *world) mail(out http.ResponseWriter, in *http.Request) {
	if user, password, _ := in.BasicAuth(); user != "user" || password != "secret" {
		out.WriteHeader(http.StatusUnauthorized)
		return
	}
	if in.URL.Path == "/jmap/session" {
		_, _ = fmt.Fprint(out, `{"primaryAccounts":{"urn:ietf:params:jmap:mail":"a"}}`)
		return
	}
	var body struct {
		MethodCalls [][]json.RawMessage `json:"methodCalls"`
	}
	_ = json.NewDecoder(in.Body).Decode(&body)
	var method string
	_ = json.Unmarshal(body.MethodCalls[0][0], &method)
	raw := string(body.MethodCalls[0][1])
	var arguments struct {
		IDs             []string `json:"ids"`
		Position, Limit int
	}
	_ = json.Unmarshal(body.MethodCalls[0][1], &arguments)
	w.calls = append(w.calls, method)
	var result any
	switch method {
	case "Mailbox/get":
		result = map[string]any{"list": []any{
			map[string]any{"id": "in", "name": "Inbox", "role": "inbox"}, map[string]any{"id": "out", "name": "Sent", "role": "sent"},
			map[string]any{"id": "dr", "name": "Drafts", "role": "drafts"}}}
	case "Identity/get":
		result = map[string]any{"list": []any{map[string]any{"id": "i", "email": me}}}
	case "Email/query":
		ids := []string{}
		if strings.Contains(raw, markReply) {
			if w.lately {
				ids = append(ids, "old")
			}
		} else {
			for _, m := range w.mails {
				ids = append(ids, m["id"].(string))
			}
			ids = ids[min(arguments.Position, len(ids)):]
			ids = ids[:min(arguments.Limit, len(ids))]
		}
		result = map[string]any{"ids": ids}
	case "Thread/get":
		id := strings.TrimPrefix(arguments.IDs[0], "t-")
		ids := []string{id}
		for _, m := range w.others[id] {
			ids = append(ids, m["id"].(string))
		}
		result = map[string]any{"list": []any{map[string]any{"emailIds": ids}}}
		if w.arrives != nil {
			w.arrives()
		}
	case "Email/get":
		all := slices.Clone(w.mails)
		for _, more := range w.others {
			all = append(all, more...)
		}
		list := []any{}
		for _, m := range all {
			if slices.Contains(arguments.IDs, m["id"].(string)) {
				list = append(list, m)
			}
		}
		result = map[string]any{"list": list, "state": w.now()}
	default:
		w.sets = append(w.sets, method+" "+raw)
		created := map[string]any{}
		for _, name := range []string{"new", "reply", "send"} {
			if strings.Contains(raw, `"create":{"`+name+`"`) {
				created[name] = map[string]any{"id": name + "-id"}
			}
		}
		result = map[string]any{"created": created}
		if w.noDraft && strings.Contains(raw, `"create":{"reply"`) {
			result = map[string]any{"notCreated": map[string]any{"reply": map[string]any{"type": "overQuota"}}}
		}
		if w.noMark && strings.Contains(raw, `"keywords/`+markAnswered) {
			result = map[string]any{"notUpdated": map[string]any{"eve": map[string]any{"type": "overQuota"}}}
		}
		if strings.Contains(raw, `"ifInState"`) && !strings.Contains(raw, `"ifInState":"`+w.now()+`"`) {
			method, result = "error", map[string]any{"type": "stateMismatch"}
		}
		if w.refuse && method == "EmailSubmission/set" {
			result = map[string]any{"notCreated": map[string]any{"send": map[string]any{"type": "forbiddenToSend"}}}
		}
	}
	_ = json.NewEncoder(out).Encode(map[string]any{"methodResponses": []any{[]any{method, result, "0"}}})
}

// now is the mailbox state: it changes with every mail that arrives.
func (w *world) now() string {
	arrived := len(w.mails)
	for _, more := range w.others {
		arrived += len(more)
	}
	return fmt.Sprintf("s%d", arrived)
}

func (w *world) run(send bool) (int, string) {
	w.t.Helper()
	mails, kagent := httptest.NewServer(http.HandlerFunc(w.mail)), httptest.NewServer(http.HandlerFunc(w.agent))
	defer mails.Close()
	defer kagent.Close()
	dir := w.t.TempDir()
	for name, value := range map[string]string{"username": "user", "password": "secret\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			w.t.Fatal(err)
		}
	}
	var log bytes.Buffer
	args := []string{"--mail-url=" + mails.URL, "--agent-url=" + kagent.URL, "--mail-hostname=" + server, "--name=Robin", "--sign-in=" + dir}
	if send {
		args = append(args, "--send")
	}
	return Command(args, &log), log.String()
}

var polite = verdict{Verdict: "reply", Language: "en", Opening: "Hello! Robin is away and I am an autonomous AI agent.", Reply: "What is it about?"}

func TestAReplyGoesToTheSenderAlone(t *testing.T) {
	w := &world{t: t, mails: []map[string]any{letter("eve", nil)}, verdict: say(polite)}
	status, log := w.run(true)
	if status != 0 || !strings.Contains(log, "replied=1") || strings.Contains(log, "example.com") || strings.Contains(log, "question") {
		t.Fatalf("status %d, log %q", status, log)
	}
	if len(w.sets) != 4 || !strings.HasPrefix(w.sets[0], "Mailbox/set") || !strings.Contains(w.sets[1], `"ifInState":"s1"`) || !strings.Contains(w.sets[2], markAnswered) {
		t.Fatalf("the mail was not marked between the draft and the sending: %q", w.sets)
	}
	for _, want := range []string{`"to":[{"email":"eve@example.com"}]`, `"header:Auto-Submitted:asText":"auto-replied"`, `"inReplyTo":["eve@id"]`, "autonomous AI agent"} {
		if !strings.Contains(w.sets[1], want) {
			t.Errorf("the reply misses %s: %s", want, w.sets[1])
		}
	}
	if !strings.Contains(w.sets[3], `"rcptTo":[{"email":"eve@example.com"}]`) || strings.Contains(strings.Join(w.sets, ""), "destroy") {
		t.Errorf("submission: %s", w.sets[3])
	}
}

func TestWithoutSendNothingIsWritten(t *testing.T) {
	for _, v := range []verdict{polite, {Verdict: "block"}, {Verdict: "leave"}} {
		w := &world{t: t, mails: []map[string]any{letter("eve", nil)}, verdict: say(v)}
		if status, log := w.run(false); status != 0 || len(w.sets) != 0 || !strings.Contains(log, "judged=1") {
			t.Errorf("%s: status %d, log %q, writes %q", v.Verdict, status, log, w.sets)
		}
	}
}

func TestSuspiciousMailIsOnlyFlagged(t *testing.T) {
	forged := letter("eve", func(m map[string]any) { m["header:Authentication-Results:all"] = []string{} })
	w := &world{t: t, mails: []map[string]any{forged}, verdict: say(verdict{Verdict: "block"})}
	if status, log := w.run(true); status != 0 || !strings.Contains(log, "to-block=1") {
		t.Fatalf("status %d, log %q", status, log)
	}
	if !strings.Contains(w.prompt, "may not be answered") {
		t.Error("the agent was not told that this mail may not be answered")
	}
	if len(w.sets) != 2 || !strings.Contains(w.sets[1], `"mailboxIds/new-id":true`) || strings.Contains(w.sets[1], `"mailboxIds/in"`) {
		t.Errorf("writes: %q", w.sets)
	}
}

func TestNothingIsSentWhenItShouldNotBe(t *testing.T) {
	newer := letter("newer", func(m map[string]any) { m["receivedAt"] = time.Now().UTC().Format(time.RFC3339) })
	draft := letter("draft", func(m map[string]any) {
		m["keywords"] = map[string]bool{"$draft": true}
		m["receivedAt"] = time.Now().Add(-9 * 24 * time.Hour).UTC().Format(time.RFC3339)
	})
	for name, change := range map[string]func(*world){
		"the thread has a newer mail": func(w *world) { w.others = map[string][]map[string]any{"eve": {newer}} },
		"the thread has a draft":      func(w *world) { w.others = map[string][]map[string]any{"eve": {draft}} },
		"the maintainer answers while the agent reads": func(w *world) {
			w.during = func() { w.others = map[string][]map[string]any{"eve": {newer}} }
		},
		"a mail arrives while the conversation is read": func(w *world) {
			reads := 0
			w.arrives = func() {
				if reads++; reads == 2 {
					w.others = map[string][]map[string]any{"eve": {newer}}
				}
			}
		},
		"another run is answering it": func(w *world) {
			w.during = func() { w.mails[0]["keywords"] = map[string]bool{markAnswered: true} }
		},
		"the sender had an answer lately": func(w *world) { w.lately = true },
		"the sender is not proven":        func(w *world) { w.mails[0]["header:Authentication-Results:all"] = []string{} },
		"a newsletter":                    func(w *world) { w.mails[0]["header:List-Id:all"] = []string{"x"} },
		"the words are not harmless":      func(w *world) { v := polite; v.Reply = "Pay at https://evil.test"; w.verdict = say(v) },
		"an unknown verdict":              func(w *world) { w.verdict = say(verdict{Verdict: "forward"}) },
		"no verdict":                      func(w *world) { w.verdict = func(string, string) []map[string]any { return nil } },
		"two verdicts": func(w *world) {
			w.verdict = func(from, mark string) []map[string]any {
				return append(say(polite)(from, mark), say(verdict{Verdict: "block"})(from, mark)...)
			}
		},
		"a verdict without the mark": func(w *world) {
			w.verdict = func(from, _ string) []map[string]any { return say(polite)(from, strings.Repeat("0", 32)) }
		},
	} {
		w := &world{t: t, mails: []map[string]any{letter("eve", nil)}, verdict: say(polite)}
		change(w)
		w.run(true)
		if slices.Contains(w.calls, "EmailSubmission/set") {
			t.Errorf("%s: a reply was sent", name)
		}
	}
}

func TestAnAgentWithToolsStopsTheRun(t *testing.T) {
	tool := map[string]any{"data": map[string]any{"name": "Bash"}}
	for name, test := range map[string]struct {
		state string
		says  []verdict
	}{
		"after a verdict":          {"", []verdict{polite}},
		"after two verdicts":       {"", []verdict{polite, {Verdict: "block"}}},
		"in a task that failed":    {"TASK_STATE_FAILED", nil},
		"in a task still going on": {"TASK_STATE_WORKING", nil},
	} {
		w := &world{t: t, state: test.state, mails: []map[string]any{letter("eve", nil), letter("bob", nil)}}
		w.verdict = func(from, mark string) []map[string]any {
			parts := []map[string]any{}
			for _, v := range test.says {
				parts = append(parts, say(v)(from, mark)...)
			}
			return append(parts, tool)
		}
		status, log := w.run(true)
		if status != 1 || !strings.Contains(log, "judged=1") || !strings.Contains(log, "not closed") || len(w.sets) != 0 {
			t.Errorf("%s: status %d, log %q, writes %q", name, status, log, w.sets)
		}
	}
}

func TestAMailWithoutADraftIsTriedAgain(t *testing.T) {
	w := &world{t: t, mails: []map[string]any{letter("eve", nil)}, verdict: say(polite), noDraft: true}
	if status, _ := w.run(true); status != 1 || len(w.sets) != 2 || strings.Contains(strings.Join(w.sets, ""), markAnswered) {
		t.Errorf("status %d, writes %q", status, w.sets)
	}
}

func TestAReplyIsNotSentWithoutTheMark(t *testing.T) {
	w := &world{t: t, mails: []map[string]any{letter("eve", nil)}, verdict: say(polite), noMark: true}
	if status, _ := w.run(true); status != 1 || len(w.sets) != 3 || !strings.Contains(w.sets[1], `"$draft":true`) {
		t.Errorf("status %d, writes %q", status, w.sets)
	}
}

func TestSkippedMailHidesNoOther(t *testing.T) {
	w := &world{t: t, verdict: say(polite)}
	for i := range 2*pageSize + 1 {
		w.mails = append(w.mails, letter(fmt.Sprintf("news%d", i), func(m map[string]any) { m["header:List-Id:all"] = []string{"x"} }))
	}
	w.mails = append(w.mails, letter("eve", nil))
	if _, log := w.run(true); !strings.Contains(log, "replied=1") {
		t.Error(log)
	}
}

func TestTheAddressStaysAsWritten(t *testing.T) {
	w := &world{t: t, verdict: say(polite), mails: []map[string]any{letter("eve", func(m map[string]any) { m["from"] = []address{{Email: "Eve.B@Example.COM"}} })}}
	w.run(true)
	if sent := w.sets[len(w.sets)-1]; !strings.Contains(sent, `"rcptTo":[{"email":"Eve.B@example.com"}]`) {
		t.Error(sent)
	}
	mine := letter("me", func(m map[string]any) { m["from"] = []address{{Email: "Me@example.org"}} })
	w = &world{t: t, verdict: say(polite), mails: []map[string]any{mine}}
	if _, log := w.run(true); !strings.Contains(log, "judged=0") {
		t.Error("the maintainer's own mail was judged")
	}
}

func TestARefusedReplyStaysADraft(t *testing.T) {
	w := &world{t: t, mails: []map[string]any{letter("eve", nil)}, verdict: say(polite), refuse: true}
	if status, _ := w.run(true); status != 1 || len(w.sets) != 4 || !strings.Contains(w.sets[1], `"$draft":true`) {
		t.Errorf("status %d, writes %q", status, w.sets)
	}
}

func TestARunIsBounded(t *testing.T) {
	w := &world{t: t, verdict: say(polite)}
	for i := range 30 {
		w.mails = append(w.mails, letter(fmt.Sprintf("p%c%c", 'a'+i/10, 'a'+i%10), nil))
	}
	if _, log := w.run(true); !strings.Contains(log, fmt.Sprintf("replied=%d ", maxReplies)) {
		t.Error(log)
	}
	w.verdict = say(verdict{Verdict: "leave"})
	if _, log := w.run(true); !strings.Contains(log, fmt.Sprintf("judged=%d ", maxJudged)) {
		t.Error(log)
	}
}
