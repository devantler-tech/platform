package meter

import (
	"bytes"
	"encoding/json"
	"io"
	"sync"
)

// observer passes an answer through and reads the usage from it. Without a
// complete, final usage the reservation stands.
type observer struct {
	body     io.ReadCloser
	protocol Protocol
	done     func(usage, bool)
	buffer   []byte
	seen     usage
	final    bool
	once     sync.Once
}

const maxLine = 32 << 20

func (o *observer) Read(p []byte) (int, error) {
	n, err := o.body.Read(p)
	o.buffer = append(o.buffer, p[:n]...)
	for {
		end := bytes.IndexByte(o.buffer, '\n')
		if end < 0 {
			break
		}
		o.line(o.buffer[:end])
		o.buffer = o.buffer[end+1:]
	}
	if len(o.buffer) > maxLine {
		o.buffer, o.final = nil, false
	}
	if err == io.EOF {
		o.line(o.buffer)
		o.finish()
	}
	return n, err
}

func (o *observer) Close() error {
	o.finish()
	return o.body.Close()
}

func (o *observer) finish() { o.once.Do(func() { o.done(o.seen, o.final) }) }

type tokens struct {
	Input        *int64 `json:"input_tokens"`
	Output       *int64 `json:"output_tokens"`
	CacheWrite   int64  `json:"cache_creation_input_tokens"`
	CacheRead    int64  `json:"cache_read_input_tokens"`
	InputDetails struct {
		Cached     int64 `json:"cached_tokens"`
		CacheWrite int64 `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
}

// line reads one server-sent event, or a whole answer that was not streamed.
func (o *observer) line(raw []byte) {
	raw = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(raw), []byte("data:")))
	if len(raw) == 0 || raw[0] != '{' {
		return
	}
	var event struct {
		Type    string  `json:"type"`
		Object  string  `json:"object"`
		Usage   *tokens `json:"usage"`
		Message struct {
			Usage *tokens `json:"usage"`
		} `json:"message"`
		Response struct {
			Usage *tokens `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &event) != nil {
		return
	}
	switch o.protocol {
	case Messages:
		switch event.Type {
		case "message_start":
			o.anthropic(event.Message.Usage, false)
		case "message_delta", "message":
			o.anthropic(event.Usage, true)
		}
	case Responses:
		switch {
		case event.Type == "response.completed" || event.Type == "response.incomplete" || event.Type == "response.failed":
			o.openAI(event.Response.Usage)
		case event.Object == "response":
			o.openAI(event.Usage)
		}
	}
}

func (o *observer) anthropic(t *tokens, last bool) {
	if t == nil {
		return
	}
	// A delta repeats totals, so the largest value seen is the total.
	if t.Input != nil {
		o.seen.input = max(o.seen.input, *t.Input)
	}
	o.seen.cacheWrite = max(o.seen.cacheWrite, t.CacheWrite)
	o.seen.cacheRead = max(o.seen.cacheRead, t.CacheRead)
	if t.Output != nil {
		o.seen.output = max(o.seen.output, *t.Output)
		o.final = o.final || last
	}
}

func (o *observer) openAI(t *tokens) {
	if t == nil || t.Input == nil || t.Output == nil {
		return
	}
	cached, written := t.InputDetails.Cached, t.InputDetails.CacheWrite
	if cached < 0 || written < 0 || cached+written > *t.Input {
		return
	}
	o.seen = usage{input: *t.Input - cached - written, cacheWrite: written, cacheRead: cached, output: *t.Output}
	o.final = true
}
