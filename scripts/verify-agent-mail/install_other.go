//go:build !darwin

package main

import (
	"context"
	"fmt"
	"io"
)

func installOnHost(_ context.Context, _ io.Reader, out io.Writer) int {
	_, _ = fmt.Fprintln(out, "AGENT_MAIL_INSTALL=UNVERIFIED stage=requires-macos")
	return 2
}
