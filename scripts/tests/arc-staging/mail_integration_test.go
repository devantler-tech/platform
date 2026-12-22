package arcstaging_test

import (
	"encoding/json"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"text/template"
)

const mailRepository = "ghcr.io/devantler-tech/platform-private-mail-bootstrap"
const mailCandidateRepository = mailRepository + "-candidate"
const mailPublisher = "https://github.com/devantler-tech/platform/.github/workflows/publish-private-mail-bootstrap.yaml@refs/heads/main"

func mailField[T any](t *testing.T, value any, keys ...string) T {
	t.Helper()
	raw := field(t, value, keys...)
	result, ok := raw.(T)
	if !ok {
		t.Fatalf("mail integration field %v has unexpected type %T", keys, raw)
	}
	return result
}

func TestPrivateMailCredentialsHaveExactSeedAndReadAuthorization(t *testing.T) {
	args, _ := captureBaoWrite(t, "bao", "write", "auth/kubernetes/role/external-secrets")
	hasSeedPolicy := false
	for _, argument := range args {
		if value, ok := strings.CutPrefix(argument, "policies="); ok {
			hasSeedPolicy = slices.Contains(strings.Split(value, ","), "vault-seed-write")
		}
	}
	if !hasSeedPolicy {
		t.Fatal("credential synchronizer must receive the seed/read policy")
	}
	_, policy := captureBaoWrite(t, "bao", "policy", "write", "vault-seed-write")
	entries := regexp.MustCompile(`(?s)path\s+"(secret/(?:data|metadata)/infrastructure/email/[^\"]+)"\s*\{\s*capabilities\s*=\s*(\[[^\]]+\])\s*\}`).FindAllStringSubmatch(policy, -1)
	// The three mailbox credentials, plus the SES relay's SMTP credential that a
	// platform-applied PushSecret copies from its AccessKey (platform#5481).
	want := map[string]bool{}
	for _, kind := range []string{"data", "metadata"} {
		for _, credential := range []string{"admin", "maintainer", "agent", "ses-smtp"} {
			want["secret/"+kind+"/infrastructure/email/"+credential] = true
		}
	}
	if len(entries) != len(want) {
		t.Fatalf("need one exact data and metadata grant per mail credential, got %d", len(entries))
	}
	for _, entry := range entries {
		if !want[entry[1]] {
			t.Fatal("mail credential authorization is duplicated or broader than its four entries")
		}
		delete(want, entry[1])
		var capabilities []string
		if err := json.Unmarshal([]byte(entry[2]), &capabilities); err != nil {
			t.Fatal(err)
		}
		slices.Sort(capabilities)
		if !reflect.DeepEqual(capabilities, []string{"create", "read", "update"}) {
			t.Fatal("mail credential grant must seed and read without list or delete authority")
		}
	}
	if strings.Contains(policy, "apps/private-mail/") {
		t.Fatal("the synchronizer must no longer write retained legacy credentials")
	}
	for _, account := range []string{"admin", "maintainer", "agent"} {
		directory := "k8s/bases/infrastructure/stalwart/administration/"
		if account == "admin" {
			directory = "k8s/bases/infrastructure/stalwart/server/"
		}
		read := readYAML(t, directory+"external-secret-"+account+".yaml")
		seed := readYAML(t, directory+"push-secret-"+account+".yaml")
		readData := mailField[[]any](t, read, "spec", "data")
		seedData := mailField[[]any](t, seed, "spec", "data")
		equal(t, len(readData), 1)
		equal(t, len(seedData), 1)
		equal(t, mailField[string](t, readData[0], "remoteRef", "key"), "infrastructure/email/"+account)
		equal(t, mailField[string](t, seedData[0], "match", "remoteRef", "remoteKey"), "infrastructure/email/"+account)
		equal(t, mailField[string](t, read, "spec", "target", "name"), "private-mail-"+account)
		equal(t, mailField[string](t, seed, "spec", "selector", "secret", "name"), "private-mail-generated-"+account)
		equal(t, mailField[string](t, seed, "spec", "updatePolicy"), "IfNotExists")
		equal(t, mailField[string](t, seed, "spec", "deletionPolicy"), "None")
	}
	// The relay credential follows its AccessKey, so it replaces rather than
	// seeds, and it writes only the username and SMTP password of that one key.
	relay := readYAML(t, "k8s/bases/infrastructure/tenants/aws/push-secret-email-smtp.yaml")
	equal(t, mailField[string](t, relay, "metadata", "namespace"), "aws")
	equal(t, mailField[string](t, relay, "spec", "selector", "secret", "name"), "email-smtp-credentials")
	equal(t, mailField[string](t, relay, "spec", "updatePolicy"), "Replace")
	equal(t, mailField[string](t, relay, "spec", "deletionPolicy"), "None")
	relayData := mailField[[]any](t, relay, "spec", "data")
	equal(t, len(relayData), 1)
	equal(t, mailField[string](t, relayData[0], "match", "secretKey"), "relay-login")
	remote := mailField[map[string]any](t, relayData[0], "match", "remoteRef")
	equal(t, len(remote), 1)
	equal(t, mailField[string](t, remote, "remoteKey"), "infrastructure/email/ses-smtp")
	templates := mailField[map[string]any](t, relay, "spec", "template", "data")
	equal(t, len(templates), 1)
	renderRelay := template.Must(template.New("relay").Option("missingkey=error").Funcs(template.FuncMap{
		"toJson": func(value string) (string, error) {
			encoded, err := json.Marshal(value)
			return string(encoded), err
		},
	}).Parse(mailField[string](t, templates, "relay-login")))
	source := map[string]string{
		"username":                       "fixture-user",
		"attribute.ses_smtp_password_v4": "fixture-smtp-password",
		"password":                       "unrelated-fixture-key",
	}
	var rendered strings.Builder
	if err := renderRelay.Execute(&rendered, source); err != nil {
		t.Fatal(err)
	}
	var pair map[string]string
	if err := json.Unmarshal([]byte(rendered.String()), &pair); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pair, map[string]string{"username": "fixture-user", "password": "fixture-smtp-password"}) {
		t.Fatal("the complete record must contain only the SMTP username and password")
	}
	delete(source, "attribute.ses_smtp_password_v4")
	rendered.Reset()
	if err := renderRelay.Execute(&rendered, source); err != nil {
		t.Fatal(err)
	}
	if json.Valid([]byte(rendered.String())) {
		t.Fatal("an incomplete source pair must produce no record for the provider to write")
	}
}

// Match the first node rule exactly as declared, including catch-all precedence.
func TestPrivateMailImageUsesItsOwnExactNodeSigner(t *testing.T) {
	rules := mailField[[]any](t, readYAML(t, "talos/cluster/verify-first-party-images.yaml"), "rules")
	for _, repository := range []string{mailRepository, mailCandidateRepository, mailRepository + "-other", mailCandidateRepository + "-other", "ghcr.io/devantler-tech/wedding-app"} {
		t.Run(repository, func(t *testing.T) {
			isMail := repository == mailRepository || repository == mailCandidateRepository
			for _, rule := range rules {
				match, err := path.Match(mailField[string](t, rule, "image"), repository)
				if err != nil {
					t.Fatal(err)
				}
				if !match {
					continue
				}
				equal(t, mailField[string](t, rule, "keyless", "issuer"), githubIssuer)
				identity, err := regexp.Compile(mailField[string](t, rule, "keyless", "subjectRegex"))
				if err != nil {
					t.Fatal(err)
				}
				equal(t, identity.MatchString(mailPublisher), isMail)
				if isMail {
					for _, forbidden := range []string{
						strings.Replace(mailPublisher, "refs/heads/main", "refs/pull/1/merge", 1),
						strings.Replace(mailPublisher, "refs/heads/main", "refs/heads/other", 1),
						strings.Replace(mailPublisher, "devantler-tech/", "other-owner/", 1),
						strings.Replace(mailPublisher, "publish-private-mail-bootstrap", "publish-coroot-node-agent-hotfix", 1),
						mailPublisher + ".other",
					} {
						if identity.MatchString(forbidden) {
							t.Fatal("mail node verification admitted another publisher")
						}
					}
				}
				return
			}
			t.Fatal("mail image verification rule is missing")
		})
	}
}

func TestPrivateMailSignerCannotAuthorizeOtherImageRepositories(t *testing.T) {
	evaluator := newImagePolicyEvaluator(t, readYAML(t, "k8s/bases/infrastructure/cluster-policies/best-practices/verify-app-images.yaml"))
	for _, repository := range []string{mailRepository, mailCandidateRepository, mailRepository + "-other", mailCandidateRepository + "-other", mailCandidateRepository + "/helper", "ghcr.io/devantler-tech/wedding-app"} {
		isMail := repository == mailRepository || repository == mailCandidateRepository
		image := repository + "@sha256:" + strings.Repeat("a", 64)
		admitted, calls := evaluator.evaluate(t, map[string][]string{"containers": {image}, "initContainers": {}, "ephemeralContainers": {}}, map[string]certificateFixture{image: {issuer: githubIssuer, subject: mailPublisher}})
		equal(t, admitted, isMail)
		if isMail {
			if !slices.Equal(calls, []string{image + "/publishprivatemail"}) {
				t.Fatal("mail image must use only its dedicated attestor")
			}
		}
	}
}
