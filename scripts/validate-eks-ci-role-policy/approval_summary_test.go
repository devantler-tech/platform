package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A widened Role moves one approved-surface line. The job summary must name
// that exact edit, taken from the real validation of a changed render. (A
// provider package update was this test's trigger until platform#6270 took
// carriers out of the ledger; it now needs no approval at all.)
func TestApprovalSummaryNamesTheExactLedgerEdit(t *testing.T) {
	role, boundary, rendered := repositoryInputs(t)
	const widenedRole = "rbac.authorization.k8s.io/v1|Role|vertical-pod-autoscaler|vpa-leader-election"
	changed := mutateRenderedDocument(t, rendered, widenedRole, func(document map[string]any) {
		rules, ok := document["rules"].([]any)
		if !ok {
			t.Fatal("vpa-leader-election Role has no rules list")
		}
		document["rules"] = append(rules, map[string]any{
			"apiGroups": []any{""}, "resources": []any{"secrets"}, "verbs": []any{"get"},
		})
	})

	validationErr := validateAuthorization(role, boundary, changed)
	var mismatch *surfaceMismatchError
	if !errors.As(validationErr, &mismatch) {
		t.Fatalf("widened Role error = %v, want an approved-surface mismatch", validationErr)
	}

	summary := filepath.Join(t.TempDir(), "summary.md")
	if err := os.WriteFile(summary, []byte("earlier step\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if written, err := writeApprovalSummary(validationErr, summary); err != nil || !written {
		t.Fatalf("write approval summary: written=%v error=%v", written, err)
	}
	contents, err := os.ReadFile(summary) //nolint:gosec // Test-owned temporary file.
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	if !strings.HasPrefix(text, "earlier step\n") {
		t.Fatalf("summary replaced earlier content:\n%s", text)
	}
	if !strings.Contains(text, "### Production authorization approval needed") || !strings.Contains(text, surfaceLedgerFile) {
		t.Fatalf("summary does not name the approval or its file:\n%s", text)
	}
	// An added entry must land where parseSurfaceLedger accepts it.
	if !strings.Contains(text, "sorted byte by byte with exactly one blank line between entries") {
		t.Fatalf("summary does not state the ledger's ordering and spacing rules:\n%s", text)
	}
	_, block, opened := strings.Cut(text, "```diff\n")
	block, _, closed := strings.Cut(block, "```\n")
	if !opened || !closed {
		t.Fatalf("summary has no complete diff block:\n%s", text)
	}
	if got, want := strings.Split(strings.TrimSuffix(block, "\n"), "\n"), mismatch.delta; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("summary lines = %q, want exactly the ledger edit %q", got, want)
	}
	removed, added := 0, 0
	for _, line := range mismatch.delta {
		if !strings.Contains(line, " "+widenedRole+" ") {
			t.Fatalf("widened Role moved an unrelated ledger line: %s", line)
		}
		switch line[0] {
		case '-':
			removed++
		case '+':
			added++
		}
	}
	if removed != 1 || added != 1 {
		t.Fatalf("widened Role edit = %d removed, %d added; want one of each: %v", removed, added, mismatch.delta)
	}
}

func TestApprovalSummaryWritesNothingWithoutAShowableMismatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		wantErr bool
	}{
		{name: "passing validation"},
		{name: "other validation error", err: errors.New("unapproved role manifest fingerprint: 0")},
		{name: "empty mismatch", err: &surfaceMismatchError{}},
		{name: "unsafe ledger line", err: errors.Join(errors.New("other"), &surfaceMismatchError{delta: []string{"+ a|b|c|d`e 0"}}), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			summary := filepath.Join(t.TempDir(), "summary.md")
			written, err := writeApprovalSummary(tc.err, summary)
			if (err != nil) != tc.wantErr || written {
				t.Fatalf("written=%v error=%v, want written=false error %v", written, err, tc.wantErr)
			}
			if _, statErr := os.Stat(summary); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("summary written for %s (stat error %v)", tc.name, statErr)
			}
		})
	}
	if written, err := writeApprovalSummary(&surfaceMismatchError{delta: []string{"+ line"}}, ""); err != nil || written {
		t.Fatalf("outside GitHub Actions: written=%v error=%v", written, err)
	}
}

// TestApprovalNoticesCarryEveryLine proves that the notices hold exactly the ledger lines, that a name
// from a pull request can't start a workflow command, and that nothing is printed without a mismatch.
func TestApprovalNoticesCarryEveryLine(t *testing.T) {
	t.Parallel()
	var delta []string
	for i := range 60 {
		delta = append(delta, fmt.Sprintf("+ v1|Role|space|name-%d %s", i, strings.Repeat("a", 64)))
	}
	delta = append(delta, "+ v1|Role|space|100%\r\n::error::forged 0")
	var out strings.Builder
	if err := writeApprovalNotices(&surfaceMismatchError{delta: delta}, true, &out); err != nil {
		t.Fatal(err)
	}
	var shown string
	notices := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	for i, notice := range notices {
		start := fmt.Sprintf("::notice file=%s,title=Approval needed (part %d of %d)::", surfaceLedgerFile, i+1, len(notices))
		text, ok := strings.CutPrefix(notice, start)
		if !ok || len(notice) > 4096 {
			t.Fatalf("notice %d of %d bytes: %q", i, len(notice), notice)
		}
		shown += strings.NewReplacer("%0A", "\n", "%0D", "\r", "%25", "%").Replace(text)
	}
	if len(notices) < 2 || shown != strings.Join(delta, "\n")+"\n" {
		t.Fatalf("%d notices show %q", len(notices), shown)
	}

	out.Reset()
	mismatch := &surfaceMismatchError{delta: []string{"+ line"}}
	for name, err := range map[string]error{
		"passing validation": writeApprovalNotices(nil, true, &out),
		"another error":      writeApprovalNotices(errors.New("other"), true, &out),
		"no lines":           writeApprovalNotices(&surfaceMismatchError{}, true, &out),
		"outside Actions":    writeApprovalNotices(mismatch, false, &out),
	} {
		if err != nil || out.Len() != 0 {
			t.Errorf("%s: %v, printed %q", name, err, out.String())
		}
	}
}
