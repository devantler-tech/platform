#!/usr/bin/env bash
# Executes the committed setup's navigation reconciliation against a fictional
# API. No cluster, credentials or identity accounts are used.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
yq -r '.spec.jobTemplate.spec.template.spec.containers[] | select(.name == "setup") | .command[2]' \
  "${1:-$repo_root/k8s/bases/apps/customer-identity/cron-job-setup.yaml}" |
  awk '/# --- Languages / { selected=1; print; next } selected && /# --- / { selected=0 } selected' >"$scratch/reconcile.sh"
[[ -s $scratch/reconcile.sh ]] || {
  echo 'No setup reconciliation selected' >&2
  exit 1
}

export customers_org_id=fictional-customers
fail() {
  echo "$1" >&2
  exit 1
}
org_label() { printf '%s' "$1"; }
assert_bilingual_guidance() {
  jq -e '
    (.loginText.description | contains("Log ind"))
    and (.loginText | .description + (.userMustBeMemberOfOrg // "") | contains("Need help? / Brug for hjælp? ned@devantler.tech"))
    and (.selectAccountText.otherUser == "Use another account / Brug en anden konto")
    and (.selectAccountText.description | contains("For GitHub or another email address, choose Use another account.")
      and contains("Vælg Brug en anden konto for at bruge GitHub eller en anden e-mailadresse."))
    and (.passwordText.description | contains("Indtast din adgangskode"))
    and (.initializeUserText.description | contains("Press Send a new code") and contains("Tryk på Send ny kode"))
    and (.initializeUserText.resendButtonText == "Send a new code / Send ny kode")
    and (.initPasswordText.description | contains("koden fra din e-mail"))
    and (.passwordResetDoneText.description | contains("Tjek din e-mail"))
    and (.verifyMfaOtpText.description | contains("koden fra din godkendelsesapp"))
    and (.loginText | .loginNameLabel == "Email / E-mail" and .loginNamePlaceholder == "name@example.com" and .userNamePlaceholder == "name@example.com"
      and .externalUserDescription == "Or sign in with / Eller log ind med")
    and (.initializeUserText.title == "Choose your password / Vælg din adgangskode")
    and (.initializeUserText.description | contains("Already have a password?") and contains("Har du allerede en adgangskode?"))
    and (.initializeDoneText.title == "Your account is ready / Din konto er klar")
    and (.initPasswordDoneText.title == "Password saved / Adgangskode gemt")
    and ([.initializeDoneText, .initPasswordDoneText, .initMfaDoneText]
      | all(.description | contains("Press Next") and contains("Tryk på Næste")))
    and (.initMfaPromptText | .title == "Protect your account / Beskyt din konto"
      and .otpOption == "Authenticator app / Godkendelsesapp"
      and .u2fOption == "This device or a security key / Denne enhed eller en sikkerhedsnøgle")
    and (.initMfaDoneText.title == "Your account is protected / Din konto er beskyttet")
    and (.initMfaPromptText.description | contains("press Next") and contains("tryk på Næste"))
    and (.initMfaOtpText | .title == "Connect your app / Forbind din app" and .secretLabel == "Key / Nøgle"
      and .codeLabel == "6 digits from the app / 6 cifre fra appen"
      and (.description | contains("You need an authenticator app") and contains("Du skal bruge en godkendelsesapp"))
      and (.descriptionOtp | length <= 500 and contains("If the field is cleared") and contains("Hvis feltet bliver tømt")))
    and .loginText.title == "Sign in / Log ind – Devantler Tech"
    and (.passwordText | .passwordLabel == "Password / Adgangskode" and .resetLinkText == "Reset password / Nulstil adgangskode")
    # Every heading, field name and button has a Danish half, and every button that
    # moves on has the name the instructions use.
    and ([.. | .nextButtonText? // empty] | length == 11 and all(. == "Next / Næste"))
    and ([.. | objects | to_entries[] | select(.key | test("^(title|.*Label|.*ButtonText|.*Option|has[A-Z].*|minLength|confirmation|otherUser|help)$")) | .value]
      | length > 50 and all(contains(" / ")))
  ' <<<"$1" >/dev/null || fail 'Missing bilingual sign-in or recovery instructions'
}
api() {
  local method=$1 route=$2 body=${3:-}
  if [[ $route == /admin/v1/restrictions && $method == GET ]]; then
    printf '%s\n' '{"allowedLanguages":["en"],"disallowPublicOrgRegistration":true}'
    return
  fi
  if [[ $route == /admin/v1/* ]]; then
    [[ -z ${api_org:-} && $shared_portal_setup == on ]] || fail 'Wrong shared sign-in scope'
    case "$method $route" in
      'GET /admin/v1/text/login/en') jq -n --slurpfile t "$scratch/shared-texts.json" '{customText:$t[0]}' ;;
      'PUT /admin/v1/text/login/en')
        assert_bilingual_guidance "$body"
        jq -e '.loginText.descriptionLinkingProcess == "Link it"
          and .logoutText.description == "Goodbye"
          and .footerText.privacyPolicy == "Privacy"
          and .footerText.help == "Website (new tab) / Hjemmeside (ny fane)"' <<<"$body" >/dev/null ||
          fail 'Shared guidance replaced existing controls'
        printf '%s\n' "$body" >"$scratch/shared-texts.json"
        printf 'shared texts\n' >>"$scratch/writes"
        ;;
      'GET /admin/v1/policies/privacy') printf '%s\n' '{"policy":{"helpLink":"https://devantler.tech/"}}' ;;
      *) fail "Unexpected shared API call: $method $route" ;;
    esac
    return
  fi
  [[ ${api_org:-} == fictional-customers ]] || fail 'Wrong organization scope'
  case "$method $route" in
    'GET /management/v1/text/login/en') jq -n --slurpfile t "$scratch/texts.json" '{customText:$t[0]}' ;;
    'PUT /management/v1/text/login/en')
      assert_bilingual_guidance "$body"
      jq -e '.footerText.help == "Website (new tab) / Hjemmeside (ny fane)"
        and (.loginText.description | contains("The portal is invitation-only.") and contains("kun adgang med invitation"))
        and .loginText.userMustBeMemberOfOrg == "Sign in with the account from your invitation email. Need help? / Brug for hjælp? ned@devantler.tech"' <<<"$body" >/dev/null || fail 'Wrong login text'
      printf '%s\n' "$body" >"$scratch/texts.json"
      printf 'texts\n' >>"$scratch/writes"
      ;;
    'GET /management/v1/policies/privacy') cat "$scratch/privacy.json" ;;
    'POST /management/v1/policies/privacy' | 'PUT /management/v1/policies/privacy')
      [[ $method == "$expected_method" ]] || fail 'Wrong create/update method'
      jq -e --argjson body "$body" '.policy | del(.details,.isDefault)
        | .helpLink="https://devantler.tech/" | . == $body' "$scratch/privacy.json" >/dev/null || fail 'Unrelated privacy settings changed'
      jq -n --argjson p "$body" '{policy:($p + {isDefault:false})}' >"$scratch/privacy.json"
      printf 'privacy\n' >>"$scratch/writes"
      ;;
    *) fail "Unexpected API call: $method $route" ;;
  esac
}
reconcile() (
  changes=()
  # shellcheck disable=SC1091
  source "$scratch/reconcile.sh"
  [[ ${#changes[@]} -le 3 ]] || fail 'Unexpected changes'
)

shared_portal_setup=on
for inherited in true false; do
  expected_method=PUT
  [[ $inherited == false ]] || expected_method=POST
  printf '{}\n' >"$scratch/texts.json"
  printf '%s\n' '{"loginText":{"descriptionLinkingProcess":"Link it","nextButtonText":"Continue"},"logoutText":{"description":"Goodbye"},"footerText":{"privacyPolicy":"Privacy"}}' >"$scratch/shared-texts.json"
  : >"$scratch/writes"
  jq -n --argjson inherited "$inherited" '{policy:{isDefault:$inherited,
    details:{sequence:"42"}, tosLink:"https://example.invalid/terms",
    privacyLink:"https://example.invalid/privacy", helpLink:"https://example.invalid/help",
    supportEmail:"support@example.invalid", docsLink:"https://example.invalid/docs",
    customLink:"https://example.invalid/tools", customLinkText:"Tools"}}' >"$scratch/privacy.json"
  reconcile
  jq -e '.policy.helpLink == "https://devantler.tech/"' "$scratch/privacy.json" >/dev/null || fail 'Website link was not installed'
  [[ $(wc -l <"$scratch/writes" | tr -d ' ') == 3 ]] || fail 'Expected two text writes and one policy write'
  reconcile
  [[ $(wc -l <"$scratch/writes" | tr -d ' ') == 3 ]] || fail 'Repeated reconciliation wrote again'
done

shared_portal_setup=off
: >"$scratch/writes"
reconcile
[[ ! -s $scratch/writes ]] || fail 'Disabled shared setup wrote again'

# A refused/malformed read must never be interpreted as an empty policy to write.
for invalid in '{}' '{"policy":null}' '{"policy":{"helpLink":17}}'; do
  printf '%s\n' "$invalid" >"$scratch/privacy.json"
  : >"$scratch/writes"
  if reconcile >"$scratch/refusal.log" 2>&1; then
    fail 'Malformed policy was accepted'
  fi
  [[ ! -s $scratch/writes ]] || fail 'Malformed policy caused a write'
done
printf 'Customer login navigation: create, update, preservation, idempotence and refusal passed\n'
