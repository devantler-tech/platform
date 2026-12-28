package main

import (
	"fmt"
	"testing"
)

func TestCodexCountsTheTokensOfThisTurnOnly(t *testing.T) {
	update := func(thread, turn string, total int, last [4]int) string {
		return fmt.Sprintf(`{"threadId":%q,"turnId":%q,"tokenUsage":{"total":{"inputTokens":%d},"last":{"inputTokens":%d,"cachedInputTokens":%d,"cacheWriteInputTokens":%d,"outputTokens":%d,"reasoningOutputTokens":1}}}`,
			thread, turn, total, last[0], last[1], last[2], last[3])
	}
	first := update("root", "main", 100, [4]int{100, 80, 5, 7})
	second := update("root", "main", 250, [4]int{150, 100, 0, 3})
	for name, tc := range map[string]struct {
		updates  []string
		children []string
		want     string
	}{
		"two calls":                  {[]string{first, second}, nil, "[lane] this turn used 65 input, 180 cached, 5 written, 10 output tokens"},
		"a repeated report":          {[]string{first, first, second, second}, nil, "[lane] this turn used 65 input, 180 cached, 5 written, 10 output tokens"},
		"an earlier turn":            {[]string{update("root", "before", 50, [4]int{50, 0, 0, 9}), first}, nil, "[lane] this turn used 15 input, 80 cached, 5 written, 7 output tokens"},
		"a subagent":                 {[]string{first, update("child", "fork", 10, [4]int{10, 4, 0, 2})}, []string{"child"}, "[lane] this turn used 21 input, 84 cached, 5 written, 9 output tokens"},
		"a subagent without figures": {[]string{first}, []string{"child"}, ""},
		"only a subagent's":          {[]string{update("child", "fork", 10, [4]int{10, 4, 0, 2})}, []string{"child"}, ""},
		"nothing reported":           {nil, nil, ""},
		"an empty report":            {[]string{update("root", "main", 0, [4]int{})}, nil, ""},
		"more cached than sent":      {[]string{update("root", "main", 5, [4]int{5, 9, 0, 1})}, nil, ""},
		"not a report":               {[]string{`[]`, `{"tokenUsage":{}}`}, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var tokens codexTokens
			for _, params := range tc.updates {
				tokens.read([]byte(params))
			}
			if got := tokens.sum("root", "main", tc.children).line(); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
