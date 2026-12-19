package lane

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// sent returns the body and beta header of a model call made with the lane's options.
func sent(t *testing.T) (map[string]any, []string) {
	t.Helper()
	opts, err := ModelOptions()
	if err != nil {
		t.Fatalf("ModelOptions: %v", err)
	}
	var body map[string]any
	var betas []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("the request body is not JSON: %v", err)
		}
		betas = r.Header.Values("anthropic-beta")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"claude-fable-5-2","content":[],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer server.Close()
	client := anthropic.NewClient(append([]option.RequestOption{
		option.WithAPIKey("none"), option.WithBaseURL(server.URL), option.WithMaxRetries(0),
	}, opts...)...)
	params := anthropic.MessageNewParams{
		Model:     "claude-fable-5-2",
		MaxTokens: 16,
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("hi"))},
	}
	// A structured output sets output_config too; the effort must join it.
	params.OutputConfig.Format = anthropic.JSONOutputFormatParam{Schema: map[string]any{"type": "object"}}
	if _, err := client.Messages.New(context.Background(), params); err != nil {
		t.Fatalf("the model call failed: %v", err)
	}
	return body, betas
}

func TestModelOptionsAddNothingWhenUnset(t *testing.T) {
	t.Setenv(effortVariable, "")
	t.Setenv(fallbackVariable, "")
	body, betas := sent(t)
	if _, ok := body["fallbacks"]; ok || len(betas) != 0 {
		t.Fatalf("an unset lane asked for a fallback: %v %v", body["fallbacks"], betas)
	}
	if config, _ := body["output_config"].(map[string]any); config["effort"] != nil {
		t.Fatalf("an unset lane asked for an effort: %v", config["effort"])
	}
}

func TestModelOptionsSetEffortAndFallback(t *testing.T) {
	t.Setenv(effortVariable, "medium")
	t.Setenv(fallbackVariable, "claude-opus-5-5")
	body, betas := sent(t)
	config, _ := body["output_config"].(map[string]any)
	if config["effort"] != "medium" || config["format"] == nil {
		t.Fatalf("the call's output_config is %v", config)
	}
	fallbacks, _ := json.Marshal(body["fallbacks"])
	if string(fallbacks) != `[{"model":"claude-opus-5-5"}]` {
		t.Fatalf("the call's fallbacks are %s", fallbacks)
	}
	if len(betas) != 1 || betas[0] != fallbackBeta {
		t.Fatalf("the call's betas are %v", betas)
	}
	if body["model"] != "claude-fable-5-2" {
		t.Fatalf("the call's model is %v", body["model"])
	}
}

func TestModelOptionsRefuseOtherValues(t *testing.T) {
	for variable, value := range map[string]string{effortVariable: "Medium", fallbackVariable: "gpt-6"} {
		t.Run(variable, func(t *testing.T) {
			t.Setenv(effortVariable, "")
			t.Setenv(fallbackVariable, "")
			t.Setenv(variable, value)
			if _, err := ModelOptions(); err == nil {
				t.Fatalf("%s=%q was taken", variable, value)
			}
		})
	}
}
