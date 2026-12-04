package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The proof signs in with an app password, handed over as a private file. Every
// other shape is refused without naming the value.
func TestMailboxSignInIsAPrivateAppPasswordFile(t *testing.T) {
	const value = "fixture-app-password-0123456789"
	write := func(t *testing.T, content string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "app-password")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	read := func(path string) (string, error) {
		return mailboxPassword(func(key string) string {
			if key == mailboxPasswordFile {
				return path
			}
			return ""
		})
	}
	for _, content := range []string{value, value + "\n", value + "\r\n"} {
		if got, err := read(write(t, content, 0o600)); err != nil || got != value {
			t.Fatal("a private app password file was refused or changed")
		}
	}
	private := write(t, value, 0o600)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(private, link); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"unset":            "",
		"relative":         "app-password",
		"missing":          filepath.Join(t.TempDir(), "absent"),
		"directory":        t.TempDir(),
		"symbolic link":    link,
		"readable by all":  write(t, value, 0o644),
		"readable by team": write(t, value, 0o640),
		"empty":            write(t, "", 0o600),
		"short":            write(t, "fifteen-charact", 0o600),
		"with a space":     write(t, "fixture app password 0123456789", 0o600),
		"two lines":        write(t, value+"\n"+value, 0o600),
		"oversized":        write(t, strings.Repeat("a", 2000), 0o600),
	} {
		got, err := read(path)
		if err == nil || err.Error() != "mailbox-credential" || got != "" {
			t.Fatalf("%s: the mailbox sign-in was accepted or its refusal was not closed", name)
		}
	}
}

const mailboxRecoverySecretScope = "${{ (inputs.confirm == 'verify-email-data-recovery' || inputs.confirm == '" + recoveryPreflightConfirm + "') && secrets.EMAIL_RECOVERY_APP_PASSWORD || '' }}"

// The workflow hands the app password over only as a file in runner memory, and
// removes it from its own environment before the driver starts.
func TestTheWorkflowHandsOverTheAppPasswordAsAPrivateFile(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/verify-email-data-recovery.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Environment string
			Steps       []struct {
				Name, Run string
				Env       map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	holders := 0
	for _, job := range workflow.Jobs {
		for _, step := range job.Steps {
			if step.Env["EMAIL_RECOVERY_APP_PASSWORD"] == "" {
				if strings.Contains(step.Run, "EMAIL_RECOVERY_APP_PASSWORD") {
					t.Fatalf("step %q uses an app password it was not given", step.Name)
				}
				continue
			}
			holders++
			if job.Environment != "prod" || step.Env["EMAIL_RECOVERY_APP_PASSWORD"] != mailboxRecoverySecretScope {
				t.Fatal("the app password must come from the protected environment")
			}
			written := strings.Index(step.Run, `printf '%s' "$EMAIL_RECOVERY_APP_PASSWORD" > "$EMAIL_RECOVERY_APP_PASSWORD_FILE"`)
			unset := strings.Index(step.Run, "unset EMAIL_RECOVERY_APP_PASSWORD\n")
			driver := strings.Index(step.Run, `"$RUNNER_TEMP/verify-email-data-recovery"`)
			memory := strings.Index(step.Run, `export EMAIL_RECOVERY_APP_PASSWORD_FILE="$private_dir/app-password"`)
			private := strings.Index(step.Run, "umask 077")
			if private < 0 || memory < private || written < memory || unset < written || driver < unset {
				t.Fatal("the app password must reach the driver only as a private file in runner memory")
			}
		}
	}
	if holders != 1 {
		t.Fatalf("exactly one step may hold the app password, got %d", holders)
	}
}
