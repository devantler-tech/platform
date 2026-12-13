// Command verify-email-data-recovery proves that Email mailbox data restores
// from a fresh backup into an isolated server. It can also capture a new backup on its own.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// main keeps the existing workflow dispatch separate from isolated readback.
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) == 3 && os.Args[1] == "read-restored-mailbox" {
		os.Exit(readRestoredMailbox(ctx, os.Args[2], os.Stdin, os.Stdout))
	}
	if len(os.Args) >= 2 && os.Args[1] == "restore-mailbox-volume" {
		handshake := len(os.Args) == 8 && os.Args[7] == "--handshake"
		if len(os.Args) == 7 || handshake {
			os.Exit(restoreMailboxVolume(ctx, os.Args[2], os.Args[3], os.Args[4], os.Args[5], os.Args[6], handshake, os.Stdin, os.Stdout))
		}
	}
	if len(os.Args) != 1 {
		_, _ = fmt.Fprintln(os.Stdout, "EMAIL_DATA_RECOVERY=UNVERIFIED stage=dispatch cleanup=NOT_STARTED")
		os.Exit(2)
	}
	os.Exit(runRecovery(ctx, os.Getenv, kubectl{}, os.Stdout))
}
func runRecovery(ctx context.Context, env func(string) string, k kubernetes, output io.Writer) int {
	i, err := authorizeDataRecovery(env)
	if err != nil {
		_, _ = fmt.Fprintln(output, "EMAIL_DATA_RECOVERY=UNVERIFIED stage=dispatch cleanup=NOT_STARTED")
		return 2
	}
	d := &recoveryDriver{i: i, k: k, env: env, refs: map[string]ownedReference{}, stage: "preflight"}
	if i.readOnly {
		checkCtx, stop := context.WithTimeout(ctx, 3*time.Minute)
		defer stop()
		_, closeSource, err := d.openSource(checkCtx)
		if err != nil {
			_, _ = fmt.Fprintf(output, "EMAIL_DATA_RECOVERY_PREFLIGHT=UNVERIFIED stage=%s writes=0\n", d.stage)
			return 2
		}
		closeSource()
		if _, err = fmt.Fprintln(output, "EMAIL_DATA_RECOVERY_PREFLIGHT=PASS source-session=VERIFIED source-census=VERIFIED writes=0"); err != nil {
			return 2
		}
		return 0
	}
	if i.rehearsal {
		return d.runRehearsal(ctx, output, d.preflight)
	}
	runCtx, cancel := context.WithTimeout(ctx, recoveryRunLimit)
	defer cancel()
	if i.backupOnly {
		if err := d.backupServingMailbox(runCtx); err != nil {
			cleanup := "NOT_STARTED"
			if d.uncertain || len(d.refs) != 0 {
				cleanup = "RETAINED"
			}
			_, _ = fmt.Fprintf(output, "EMAIL_DATA_BACKUP=UNVERIFIED stage=%s cleanup=%s\n", d.stage, cleanup)
			return 2
		}
		if _, err := fmt.Fprintln(output, "EMAIL_DATA_BACKUP=PASS source=RETAINED data=CAPTURED backup=RETAINED_24H"); err != nil {
			return 2
		}
		return 0
	}
	if err = d.execute(runCtx); err != nil {
		cleanup := "NOT_STARTED"
		if d.started || d.uncertain || len(d.refs) != 0 {
			cleanup = "RETAINED"
		}
		_, _ = fmt.Fprintf(output, "EMAIL_DATA_RECOVERY=UNVERIFIED stage=%s cleanup=%s\n", d.stage, cleanup)
		return 2
	}
	d.stage = "cleanup"
	// Cleanup keeps dispatch context values but has an independent deadline:
	// cancellation after verification must not interrupt resource disposal.
	cleanupCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), recoveryCleanupLimit)
	defer finish()
	if err = d.cleanupRestore(cleanupCtx); err != nil {
		_, _ = fmt.Fprintln(output, "EMAIL_DATA_RECOVERY=UNVERIFIED stage=cleanup cleanup=RETAINED")
		return 2
	}
	receipt, err := recoveryReceipt(d.verdicts)
	if err != nil {
		_, _ = fmt.Fprintln(output, "EMAIL_DATA_RECOVERY=UNVERIFIED stage=receipt cleanup=VERIFIED")
		return 2
	}
	if _, err := fmt.Fprintln(output, receipt); err != nil {
		return 2
	}
	return 0
}

// recoveryReceipt names each census category with a closed verdict only.
func recoveryReceipt(verdicts map[string]string) (string, error) {
	receipt := "EMAIL_DATA_RECOVERY=PASS"
	for _, category := range []string{"messages", "mailboxes", "calendars", "tasks", "settings"} {
		verdict := verdicts[category]
		if verdict != "VERIFIED" && (verdict != "EMPTY" || category == "messages" || category == "mailboxes" || category == "settings") {
			return "", errors.New("receipt")
		}
		receipt += " " + category + "=" + verdict
	}
	if len(verdicts) != 5 {
		return "", errors.New("receipt")
	}
	return receipt + " storage=ENCRYPTED source=RETAINED restore_cleanup=VERIFIED backup=RETAINED_24H", nil
}
