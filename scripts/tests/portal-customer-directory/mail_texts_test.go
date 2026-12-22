package portaldirectory

import (
	"bytes"
	"encoding/json"
	"html"
	htmltemplate "html/template"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	texttemplate "text/template"
)

type mailTexts struct {
	Title, PreHeader, Subject, Greeting, Text, ButtonText, FooterText string
}

func mailTextsFile(t *testing.T) string {
	t.Helper()
	program, ok := field(t, manifest(t, "k8s/bases/apps/customer-identity/config-map-zitadel-mail-texts.yaml"), "data", "mail-texts.jq").(string)
	if !ok {
		t.Fatal("missing mail texts program")
	}
	path := filepath.Join(t.TempDir(), "mail-texts.jq")
	if err := os.WriteFile(path, []byte(program), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func declaredMailTexts(t *testing.T) map[string]mailTexts {
	t.Helper()
	output, err := exec.Command("jq", "-nc", "-f", mailTextsFile(t)).Output()
	if err != nil {
		t.Fatal(err)
	}
	var messages []struct {
		Path  string
		Texts mailTexts
	}
	if err := json.Unmarshal(output, &messages); err != nil {
		t.Fatal(err)
	}
	texts := map[string]mailTexts{}
	for _, message := range messages {
		texts[message.Path] = message.Texts
	}
	return texts
}

// renderLikeZITADEL follows v4.20.8: it escapes the arguments, fills them into
// the text, renders the HTML template twice and unescapes the result once
// (internal/notification/types and internal/notification/templates).
func renderLikeZITADEL(t *testing.T, texts mailTexts, args map[string]string) string {
	t.Helper()
	escaped := map[string]string{}
	for key, value := range args {
		escaped[key] = html.EscapeString(value)
	}
	fill := func(text string) string {
		var out bytes.Buffer
		if err := texttemplate.Must(texttemplate.New("").Option("missingkey=error").Parse(text)).Execute(&out, escaped); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	data := map[string]string{"Greeting": fill(texts.Greeting), "Text": fill(texts.Text), "ButtonText": fill(texts.ButtonText), "FooterText": fill(texts.FooterText)}
	page := `<html><body><div>{{.Greeting}}</div><div>{{.Text}}</div><a href="https://example.invalid/">{{.ButtonText}}</a><div>{{.FooterText}}</div></body></html>`
	for range 2 {
		var out bytes.Buffer
		if err := htmltemplate.Must(htmltemplate.New("").Parse(page)).Execute(&out, data); err != nil {
			t.Fatal(err)
		}
		page = out.String()
	}
	return html.UnescapeString(page)
}

func TestCustomerEmailsAreCompleteInBothLanguages(t *testing.T) {
	declared := declaredMailTexts(t)
	args := map[string]string{"FirstName": `<img src=x onerror=alert(1)>`, "PreferredLoginName": "client@example.invalid", "Code": "ABC123"}
	for path, wants := range map[string][]string{
		"init":            {"Velkommen til din kundeportal", "Welcome to your client portal", "client@example.invalid", "ABC123", "Kom i gang · Get started"},
		"invite_user":     {"Velkommen til din kundeportal", "Welcome to your client portal"},
		"passwordreset":   {"Nulstil din adgangskode", "Reset your password", "ABC123"},
		"verifyemail":     {"Bekræft din e-mailadresse", "Confirm your email address", "ABC123"},
		"password_change": {"Din adgangskode er ændret", "Your password has changed"},
	} {
		texts, ok := declared[path]
		if !ok {
			t.Errorf("%s: not declared", path)
			continue
		}
		page := renderLikeZITADEL(t, texts, args)
		for _, want := range append(wants, "Hej &lt;img", "CVR 46830385", "<div style='") {
			if !strings.Contains(page, want) {
				t.Errorf("%s: the email lacks %q", path, want)
			}
		}
		if strings.Contains(page, "<img") || strings.Contains(texts.Text, "http") {
			t.Errorf("%s: unescaped customer text or a remote link in the text", path)
		}
		if strings.Count(texts.Text, "<div") != strings.Count(texts.Text, "</div>") {
			t.Errorf("%s: unbalanced markup", path)
		}
		// Each English line stands beneath its Danish one, in the title, the paragraphs and the steps.
		if strings.Count(texts.Text, "<br><span lang='en'") < strings.Count(texts.Text, "<p style='margin:0 0 16px'>") || strings.Contains(texts.Text, ".You ") {
			t.Errorf("%s: an English line runs on from the Danish one", path)
		}
		// ZITADEL sends these lines as they are, and SMTP allows 998 bytes in one.
		for line := range strings.SplitSeq(page, "\n") {
			if len(line) > 900 {
				t.Errorf("%s: a line of %d bytes would be refused by the mail server", path, len(line))
			}
		}
		// The byte limits of ZITADEL's message text API, and no markup outside the text.
		if len(texts.Text) > 40000 || len(texts.Greeting) > 4000 || len(texts.Subject) > 2000 || strings.Contains(texts.Subject, "<") {
			t.Errorf("%s: ZITADEL would refuse or misplace a text", path)
		}
	}
	if len(declared) != 5 {
		t.Errorf("%d emails are declared, want 5", len(declared))
	}
}

func TestCustomerEmailsAreWrittenOnceAndRestoredAfterDrift(t *testing.T) {
	harness := `set -euo pipefail
state=$1
mail_texts_file=$2
customers_org_id=42
changes=()
fail() { printf '%s\n' "$1" >&2; exit 1; }
org_label() { printf Customers; }
api() {
  [[ $api_org == 42 ]] || fail 'wrong organization'
  local file; file=$state/$(basename "$(dirname "$2")")
  [[ $2 == /management/v1/text/message/*/en ]] || fail "unexpected path $2"
  case $1 in
    GET) if [[ -f $file ]]; then jq -c '{customText: (. + {details: {}})}' "$file"; else printf '{"customText":{"isDefault":true,"subject":"Initialize User"}}'; fi ;;
    PUT) printf '%s' "$3" > "$file" ;;
    *) fail "unexpected method $1" ;;
  esac
}
` + producerFunction(t, "reconcile_mail_texts") + `
reconcile_mail_texts; printf '%s ' "${#changes[@]}"
changes=(); reconcile_mail_texts; printf '%s ' "${#changes[@]}"
jq -c '.subject = "Edited in the console"' "$state/init" > "$state/init.next"; mv "$state/init.next" "$state/init"
changes=(); reconcile_mail_texts; printf '%s' "${changes[*]}"
`
	cmd := exec.Command("bash", "-s", "--", t.TempDir(), mailTextsFile(t))
	cmd.Stdin = strings.NewReader(harness)
	output, err := cmd.CombinedOutput()
	if err != nil || string(output) != "5 0 set the init email of Customers" {
		t.Fatalf("unexpected reconciliation: %v %q", err, output)
	}
}
