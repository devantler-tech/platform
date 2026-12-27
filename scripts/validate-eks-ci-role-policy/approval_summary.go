package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// writeApprovalSummary appends the approved-surface lines an unapproved render
// needs to the GitHub job summary at summaryPath, so a reviewer sees the exact
// approval edit on the pull request instead of only inside a failed log (#4773).
// It approves nothing: the edit stays a reviewed change to the ledger file, and
// the validator still fails. Errors other than a surface mismatch, or an empty
// summaryPath outside GitHub Actions, write nothing. It reports whether it wrote.
func writeApprovalSummary(validationErr error, summaryPath string) (bool, error) {
	var mismatch *surfaceMismatchError
	if summaryPath == "" || !errors.As(validationErr, &mismatch) || len(mismatch.delta) == 0 {
		return false, nil
	}
	var body strings.Builder
	body.WriteString("### Production authorization approval needed\n\n")
	fmt.Fprintf(&body, "The rendered production authorization surface differs from `%s`. "+
		"If this change is intended, approve it by making exactly these edits to that file "+
		"(`-` remove the line, `+` add it, keeping the file sorted byte by byte with exactly one blank line between entries)"+
		"and committing them for review:\n\n", surfaceLedgerFile)
	body.WriteString("```diff\n")
	for _, line := range mismatch.delta {
		// Ledger lines never contain a backtick; refusing one keeps the fence intact.
		if strings.Contains(line, "`") {
			return false, fmt.Errorf("ledger line cannot be shown safely: %q", line)
		}
		body.WriteString(line + "\n")
	}
	body.WriteString("```\n")

	file, err := os.OpenFile(summaryPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // GitHub-provided summary path.
	if err != nil {
		return false, err
	}
	if _, err := file.WriteString(body.String()); err != nil {
		_ = file.Close()
		return false, err
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	return true, nil
}

// noticeLimit keeps a notice below the 4 KiB at which GitHub cuts its text off.
const noticeLimit = 3500

// writeApprovalNotices prints the same lines as notices on the check. A job summary can't be read
// through GitHub's API and a log lies on another host, so an agent that finishes a dependency update
// sees neither (devantler-tech/monorepo#4368). Notices approve nothing either. Each one states which
// part it is, because GitHub shows at most ten for a step. Outside GitHub Actions nothing is printed.
func writeApprovalNotices(validationErr error, inActions bool, out io.Writer) error {
	var mismatch *surfaceMismatchError
	if !inActions || !errors.As(validationErr, &mismatch) || len(mismatch.delta) == 0 {
		return nil
	}
	parts := []string{""}
	for _, line := range mismatch.delta {
		if len(parts[len(parts)-1])+len(line) > noticeLimit {
			parts = append(parts, "")
		}
		parts[len(parts)-1] += line + "\n"
	}
	// The names in these lines come from the pull request. Escaped, they can't start another command.
	escape := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	for i, part := range parts {
		if _, err := fmt.Fprintf(out, "::notice file=%s,title=Approval needed (part %d of %d)::%s\n",
			surfaceLedgerFile, i+1, len(parts), escape.Replace(part)); err != nil {
			return err
		}
	}
	return nil
}
