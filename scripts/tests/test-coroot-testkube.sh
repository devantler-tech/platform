#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
workflow=.github/workflows/validate-coroot-security-progress.yaml
suite=k8s/bases/infrastructure/tests/coroot-security
runner_values=tests/testkube/runner-values.yaml
scope=$PWD/.github/scripts/scope-coroot-testkube.sh
playwright_version=$(jq -er '.dependencies.playwright | select(test("^[0-9]+\\.[0-9]+\\.[0-9]+$"))' "$suite/package.json")
jq -e --arg version "$playwright_version" '
  .packages["node_modules/playwright"].version == $version
  and .packages["node_modules/playwright-core"].version == $version
' "$suite/package-lock.json" >/dev/null

cmp <(yq -N '.["on"].pull_request.paths[]' "$workflow") <(yq -N '.["on"].push.paths[]' "$workflow")
for job in runtime-tools native-coroot; do
  JOB="$job" yq --exit-status '.jobs[strenv(JOB)].needs == "scope"' "$workflow" >/dev/null
done

fixture=$(mktemp -d)
trap 'rm -rf -- "$fixture"' EXIT
git -C "$fixture" init --quiet
mkdir -p "$fixture/$(dirname "$workflow")" "$fixture/$suite" "$fixture/$(dirname "$runner_values")"
cp "$workflow" "$fixture/$workflow"
cp "$runner_values" "$fixture/$runner_values"
fixture_commit() {
  git -C "$fixture" add -- "$@"
  git -C "$fixture" -c user.name=Fixture -c user.email=fixture@example.invalid \
    -c commit.gpgsign=false commit --quiet -m fixture
  git -C "$fixture" rev-parse HEAD
}
scope_fixture() { (cd "$fixture" && bash "$scope" "$@"); }
base=$(fixture_commit "$workflow" "$runner_values")
touch "$fixture/README.md"
unrelated=$(fixture_commit README.md)
[[ $(scope_fixture "$base" "$unrelated") == 'relevant=false' ]]
[[ $(scope_fixture invalid "$unrelated") == 'relevant=true' ]]
touch "$fixture/$suite/browser-test.sh"
relevant=$(fixture_commit "$suite/browser-test.sh")
[[ $(scope_fixture "$base" "$relevant") == 'relevant=true' ]]
[[ $(scope_fixture "$base" "$unrelated") == 'relevant=true' ]]
printf '\n# Test fixture change\n' >>"$fixture/$runner_values"
runner_update=$(fixture_commit "$runner_values")
if [[ $(scope_fixture "$relevant" "$runner_update") != 'relevant=true' ]]; then
  printf '%s\n' 'A Testkube runner values change must select the Coroot suite' >&2
  exit 1
fi

if [[ $(yq -N '.jobs["native-coroot"].steps[] | select(.uses | test("^kubeshop/setup-testkube@[a-f0-9]{40}$")) | .name' "$workflow") != 'Set up the Testkube CLI' ]]; then
  printf '%s\n' 'The Coroot dashboard journey must run through the pinned Testkube setup action' >&2
  exit 1
fi

kubectl kustomize "$suite" | yq -N -o=json 'select(.kind == "TestWorkflow")' |
  jq -es --arg version "$playwright_version" '
    length == 1 and (.[0] | .metadata.name == "platform-coroot-security-e2e"
      and (.spec.container.image | contains("@sha256:"))
      and .spec.content.tarball == [{"url":"http://coroot-browser-fixture:18082/playwright.tar.gz","path":"/data/browser-tools"}]
      and [.spec.steps[] | select(.run != null) | .name] ==
        ["Check persisted dashboards through the Coroot API", "Render the dashboards in Chromium"]
      and any(.spec.steps[]; .name == "Render the dashboards in Chromium"
        and (.container.image | startswith("mcr.microsoft.com/playwright:v" + $version + "-noble@sha256:")))
      and any(.spec.steps[]; .condition == "always" and .artifacts.paths != null))
  ' >/dev/null
test -z "$(yq -N '.jobs["runtime-tools"].steps[] | select(.uses | test("^kubeshop/setup-testkube@")) | .name' "$workflow")"
printf '%s\n' 'PASS: Coroot API and browser journey runs in Testkube; helper validation remains in CI'
