package meter

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/platform/scripts/agent-engine/budget"
)

var (
	price = Price{Input: 4, CacheWrite: 5, CacheRead: 0.2, Output: 20}
	lanes = map[string]Lane{
		"a": {Protocol: Messages, Model: "strong", MaxOutput: 1000, Price: price},
		"o": {Protocol: Responses, Model: "cheap", MaxOutput: 1000, Price: Price{Input: 1, CacheWrite: 1, CacheRead: 0.1, Output: 5, LongFrom: 500, Long: 2}},
	}
)

type fixture struct {
	url    string
	meter  *Meter
	ledger *budget.Ledger
	calls  *atomic.Int64
	last   *atomic.Value
}

func setup(t *testing.T, limit budget.Micro, status int, answer string) fixture {
	t.Helper()
	calls, last := &atomic.Int64{}, &atomic.Value{}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		last.Store(r.URL.Path + " " + string(body))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(provider.Close)
	dir := t.TempDir()
	ledger, err := budget.Open(filepath.Join(dir, "l"), filepath.Join(dir, "stop"), budget.Limits{Month: limit, Day: limit, Run: limit}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	configured := map[string]Lane{}
	for name, lane := range lanes {
		lane.Upstream = provider.URL
		configured[name] = lane
	}
	m, err := New(ledger, configured, http.DefaultTransport)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(m)
	t.Cleanup(server.Close)
	return fixture{server.URL, m, ledger, calls, last}
}

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

const (
	messagesStream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_creation_input_tokens\":100,\"cache_read_input_tokens\":1000,\"output_tokens\":1}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":50}}\n\n"
	responsesStream = "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":10,\"input_tokens_details\":{\"cached_tokens\":60}}}}\n\n"
)

func TestUsageIsSettledAtTheProvidersPrices(t *testing.T) {
	for name, tc := range map[string]struct {
		lane, path, body, answer string
		want                     budget.Micro
	}{
		// 10*4 + 100*5 + 1000*0.2 + 50*20, rounded up
		"messages stream":  {"a", "messages", `{"model":"strong","max_tokens":100}`, messagesStream, 1741},
		"messages whole":   {"a", "messages", `{"model":"strong","max_tokens":100}`, `{"type":"message","usage":{"input_tokens":10,"output_tokens":5}}`, 141},
		"responses stream": {"o", "responses", `{"model":"cheap"}`, responsesStream, 97},
		"responses whole":  {"o", "responses", `{"model":"cheap"}`, `{"object":"response","usage":{"input_tokens":10,"output_tokens":2}}`, 21},
		"long input doubles": {"o", "responses", `{"model":"cheap"}`,
			`{"object":"response","usage":{"input_tokens":501,"output_tokens":1}}`, 1013},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, budget.USD(1), http.StatusOK, tc.answer)
			done, err := f.meter.OpenRun(tc.lane, "r")
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			status, body := post(t, f.url+"/lanes/"+tc.lane+"/v1/"+tc.path, tc.body)
			if status != http.StatusOK || body != tc.answer {
				t.Fatalf("the answer changed: %d %q", status, body)
			}
			if got := f.ledger.Totals("r").Run; got != tc.want {
				t.Fatalf("charged %d, want %d", got, tc.want)
			}
		})
	}
}

func TestAnUnclearAnswerCostsTheWholeReservation(t *testing.T) {
	body := `{"max_tokens":100,"model":"strong"}`
	full := price.worst(int64(len(body)), 100)
	for name, answer := range map[string]string{
		"no usage":   `{"type":"message"}`,
		"cut stream": strings.SplitAfter(messagesStream, "\n\n")[0],
		"not json":   "hello",
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, budget.USD(1), http.StatusOK, answer)
			done, _ := f.meter.OpenRun("a", "r")
			defer done()
			post(t, f.url+"/lanes/a/v1/messages", body)
			if got := f.ledger.Totals("r").Run; got != full {
				t.Fatalf("charged %d, want %d", got, full)
			}
		})
	}
	t.Run("server error", func(t *testing.T) {
		f := setup(t, budget.USD(1), http.StatusInternalServerError, "")
		done, _ := f.meter.OpenRun("a", "r")
		defer done()
		post(t, f.url+"/lanes/a/v1/messages", body)
		if got := f.ledger.Totals("r").Run; got != full {
			t.Fatalf("charged %d, want %d", got, full)
		}
	})
	t.Run("refused by the provider", func(t *testing.T) {
		f := setup(t, budget.USD(1), http.StatusTooManyRequests, "")
		done, _ := f.meter.OpenRun("a", "r")
		defer done()
		post(t, f.url+"/lanes/a/v1/messages", body)
		if got := f.ledger.Totals("r").Run; got > 1 {
			t.Fatalf("charged %d for nothing", got)
		}
	})
}

func TestNothingReachesTheProviderWithoutRunBudgetOrPermission(t *testing.T) {
	ok := `{"model":"strong","max_tokens":10}`
	for name, tc := range map[string]struct {
		limit      budget.Micro
		open       bool
		path, body string
		status     int
	}{
		"no open run":       {budget.USD(1), false, "/lanes/a/v1/messages", ok, 403},
		"no budget":         {1, true, "/lanes/a/v1/messages", ok, 402},
		"another model":     {budget.USD(1), true, "/lanes/a/v1/messages", `{"model":"dearer","max_tokens":10}`, 400},
		"another endpoint":  {budget.USD(1), true, "/lanes/a/v1/files", ok, 403},
		"path trick":        {budget.USD(1), true, "/lanes/a/v1/messages/batches", ok, 403},
		"unknown lane":      {budget.USD(1), true, "/lanes/x/v1/messages", ok, 403},
		"other lane":        {budget.USD(1), true, "/lanes/o/v1/responses", `{"model":"cheap"}`, 403},
		"provider-run tool": {budget.USD(1), true, "/lanes/a/v1/messages", `{"model":"strong","max_tokens":10,"tools":[{"type":"web_search_20260209"}]}`, 400},
		"fast mode":         {budget.USD(1), true, "/lanes/a/v1/messages", `{"model":"strong","max_tokens":10,"speed":"fast"}`, 400},
		"dearer tier":       {budget.USD(1), true, "/lanes/a/v1/messages", `{"model":"strong","max_tokens":10,"service_tier":"auto"}`, 400},
		"hidden key":        {budget.USD(1), true, "/lanes/a/v1/messages", `{"model":"strong","Model":"dearer","max_tokens":10}`, 400},
		"not json":          {budget.USD(1), true, "/lanes/a/v1/messages", `[]`, 400},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, tc.limit, http.StatusOK, messagesStream)
			if tc.open {
				done, err := f.meter.OpenRun("a", "r")
				if err != nil {
					t.Fatal(err)
				}
				defer done()
			}
			status, body := post(t, f.url+tc.path, tc.body)
			if status != tc.status || f.calls.Load() != 0 {
				t.Fatalf("status %d (want %d), provider calls %d: %s", status, tc.status, f.calls.Load(), body)
			}
		})
	}
}

func TestOutputIsAlwaysLimited(t *testing.T) {
	f := setup(t, budget.USD(1), http.StatusOK, responsesStream)
	done, _ := f.meter.OpenRun("o", "r")
	defer done()
	for _, body := range []string{`{"model":"cheap"}`, `{"model":"cheap","max_output_tokens":999999}`} {
		post(t, f.url+"/lanes/o/v1/responses", body)
		if got := f.last.Load().(string); got != `/v1/responses {"max_output_tokens":1000,"model":"cheap"}` {
			t.Fatalf("sent %q", got)
		}
	}
}

func TestALaneServesOneRunAndClosesWithIt(t *testing.T) {
	f := setup(t, budget.USD(1), http.StatusOK, messagesStream)
	done, _ := f.meter.OpenRun("a", "one")
	if _, err := f.meter.OpenRun("a", "two"); err == nil {
		t.Fatal("a second run must wait")
	}
	done()
	if status, _ := post(t, f.url+"/lanes/a/v1/messages", `{"model":"strong","max_tokens":10}`); status != 403 {
		t.Fatalf("a finished run could still spend: %d", status)
	}
}

func TestALaneWithoutAPriceIsRefused(t *testing.T) {
	if _, err := New(nil, map[string]Lane{"a": {Protocol: Messages, Upstream: "http://x", Model: "m", MaxOutput: 1}}, nil); err == nil {
		t.Fatal("want an error")
	}
}
