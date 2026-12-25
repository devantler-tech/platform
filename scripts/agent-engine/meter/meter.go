// Package meter is the only way the engine's paid agents reach a model. It
// forwards the providers' own protocols unchanged, reserves the most a call can
// cost before it leaves, and settles what the provider reports afterwards. A
// lane without an open run gets nothing.
package meter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"

	"github.com/devantler-tech/platform/scripts/agent-engine/budget"
)

// Price is in US dollars per million tokens. Above LongFrom input tokens every
// token of the call costs Long times as much (0 means there is no such step).
type Price struct {
	Input      float64 `json:"input"`
	CacheWrite float64 `json:"cacheWrite"`
	CacheRead  float64 `json:"cacheRead"`
	Output     float64 `json:"output"`
	LongFrom   int64   `json:"longFrom"`
	Long       float64 `json:"long"`
}

// Protocol is a provider's own wire format.
type Protocol string

// The two protocols the native harnesses speak.
const (
	Messages  Protocol = "messages"  // Anthropic, POST /v1/messages
	Responses Protocol = "responses" // OpenAI, POST /v1/responses
)

// Lane is one provider and one fixed model.
type Lane struct {
	Protocol  Protocol `json:"protocol"`
	Upstream  string   `json:"upstream"`
	Model     string   `json:"model"`
	MaxOutput int64    `json:"maxOutput"`
	Price     Price    `json:"price"`
}

const maxBody = 32 << 20

type usage struct {
	input, cacheWrite, cacheRead, output int64
}

func (p Price) cost(u usage) budget.Micro {
	factor := 1.0
	if p.LongFrom > 0 && u.input+u.cacheWrite+u.cacheRead > p.LongFrom {
		factor = max(p.Long, 1)
	}
	// Dollars per million tokens is Micro per token.
	total := float64(u.input)*p.Input + float64(u.cacheWrite)*p.CacheWrite +
		float64(u.cacheRead)*p.CacheRead + float64(u.output)*p.Output
	return budget.Micro(total*factor) + 1
}

// worst is the most a call can cost: a token is at least one byte, and every
// input token is priced as the dearest kind.
func (p Price) worst(bodyBytes, maxOutput int64) budget.Micro {
	dearest := max(p.Input, p.CacheWrite)
	total := float64(bodyBytes)*dearest + float64(maxOutput)*p.Output
	return budget.Micro(total*max(p.Long, 1)) + 1
}

// Meter is an http.Handler for /lanes/<lane>/v1/...
type Meter struct {
	ledger *budget.Ledger
	lanes  map[string]Lane
	client http.RoundTripper

	mu   sync.Mutex
	runs map[string]string
}

// New checks the lanes. A lane without a complete price could not be limited.
func New(ledger *budget.Ledger, lanes map[string]Lane, client http.RoundTripper) (*Meter, error) {
	for name, lane := range lanes {
		if _, err := url.ParseRequestURI(lane.Upstream); err != nil {
			return nil, fmt.Errorf("lane %s: %w", name, err)
		}
		p := lane.Price
		if lane.Model == "" || lane.MaxOutput <= 0 || p.Input <= 0 || p.CacheWrite <= 0 || p.CacheRead <= 0 || p.Output <= 0 {
			return nil, fmt.Errorf("lane %s needs a model, an output limit and every price", name)
		}
		if lane.Protocol != Messages && lane.Protocol != Responses {
			return nil, fmt.Errorf("lane %s: unknown protocol %q", name, lane.Protocol)
		}
	}
	return &Meter{ledger: ledger, lanes: lanes, client: client, runs: map[string]string{}}, nil
}

// OpenRun lets one run use a lane until the returned function is called.
func (m *Meter) OpenRun(lane, run string) (func(), error) {
	if err := m.ledger.Check(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.lanes[lane]; !exists {
		return nil, fmt.Errorf("unknown lane %q", lane)
	}
	if other, busy := m.runs[lane]; busy {
		return nil, fmt.Errorf("lane %s is used by run %s", lane, other)
	}
	m.runs[lane] = run
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.runs[lane] == run {
			delete(m.runs, lane)
		}
	}, nil
}

func (m *Meter) run(lane string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runs[lane]
}

func refuse(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": "engine_refused", "message": reason},
	})
}

func (m *Meter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/lanes/"), "/")
	lane, exists := m.lanes[name]
	if !exists || r.Method != http.MethodPost || path != "v1/"+string(lane.Protocol) {
		refuse(w, http.StatusForbidden, "only a configured lane's model call is allowed")
		return
	}
	run := m.run(name)
	if run == "" {
		refuse(w, http.StatusForbidden, "this lane has no open run")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		refuse(w, http.StatusRequestEntityTooLarge, "the request is too large")
		return
	}
	body, maxOutput, err := lane.admit(body)
	if err != nil {
		refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	id, err := m.ledger.Reserve(run, name, lane.Price.worst(int64(len(body)), maxOutput))
	if err != nil {
		// 402 is not retried by the harnesses, unlike 429.
		refuse(w, http.StatusPaymentRequired, err.Error())
		return
	}
	upstream, _ := url.Parse(lane.Upstream)
	settle := func(u usage, ok bool) {
		if ok {
			_ = m.ledger.Settle(id, lane.Price.cost(u))
		}
	}
	proxy := httputil.ReverseProxy{
		Transport: m.client,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(upstream)
			p.Out.URL.Path = strings.TrimSuffix(upstream.Path, "/") + "/" + path
			p.Out.URL.RawPath = ""
			p.Out.URL.RawQuery = ""
			p.Out.Body = io.NopCloser(bytes.NewReader(body))
			p.Out.ContentLength = int64(len(body))
			// The answer has to be readable for its usage.
			p.Out.Header.Set("Accept-Encoding", "identity")
		},
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusOK {
				resp.Body = &observer{body: resp.Body, protocol: lane.Protocol, done: settle}
			} else if resp.StatusCode >= 400 && resp.StatusCode < 500 {
				settle(usage{}, true) // the provider refused it: nothing was generated
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			refuse(w, http.StatusBadGateway, "the provider could not be reached")
		},
	}
	proxy.ServeHTTP(w, r)
}

// admit refuses whatever would make the cost unknowable, and fixes the output
// limit where the harness sends none.
func (l Lane) admit(body []byte) ([]byte, int64, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, 0, errors.New("the request is not a JSON object")
	}
	// A key that differs only in case could be read differently upstream.
	for key := range fields {
		if key != strings.ToLower(key) {
			return nil, 0, fmt.Errorf("unexpected field %q", key)
		}
	}
	var model string
	if json.Unmarshal(fields["model"], &model) != nil || model != l.Model {
		return nil, 0, fmt.Errorf("this lane only runs %s", l.Model)
	}
	// Stored context is billed but not visible here; the rest changes the price
	// or lets the work outlive the call.
	for _, key := range []string{
		"previous_response_id", "conversation", "prompt", "background",
		"speed", "fallbacks", "container", "mcp_servers", "inference_geo",
	} {
		if raw, set := fields[key]; set && string(raw) != "null" && string(raw) != "false" {
			return nil, 0, fmt.Errorf("%s is not allowed", key)
		}
	}
	if raw, set := fields["service_tier"]; set && string(raw) != "null" &&
		string(raw) != `"default"` && string(raw) != `"standard_only"` {
		return nil, 0, errors.New("only the standard service tier is allowed")
	}
	if err := l.admitTools(fields["tools"]); err != nil {
		return nil, 0, err
	}
	key := "max_tokens"
	if l.Protocol == Responses {
		key = "max_output_tokens"
	}
	limit := l.MaxOutput
	if raw, set := fields[key]; set && string(raw) != "null" {
		var asked int64
		if json.Unmarshal(raw, &asked) != nil || asked <= 0 {
			return nil, 0, fmt.Errorf("%s is not valid", key)
		}
		limit = min(asked, l.MaxOutput)
	}
	fields[key] = json.RawMessage(fmt.Sprint(limit))
	out, err := json.Marshal(fields)
	return out, limit, err
}

// admitTools allows tools the agent runs itself. A tool the provider runs has
// its own charge.
func (l Lane) admitTools(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var tools []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &tools) != nil {
		return errors.New("tools are not valid")
	}
	for _, tool := range tools {
		ok := false
		switch l.Protocol {
		case Messages:
			ok = tool.Type == "" || tool.Type == "custom" || strings.HasPrefix(tool.Type, "bash_") ||
				strings.HasPrefix(tool.Type, "text_editor_") || strings.HasPrefix(tool.Type, "memory_")
		case Responses:
			ok = tool.Type == "function" || tool.Type == "custom" || tool.Type == "local_shell"
		}
		if !ok {
			return fmt.Errorf("the provider-run tool %q is not allowed", tool.Type)
		}
	}
	return nil
}
