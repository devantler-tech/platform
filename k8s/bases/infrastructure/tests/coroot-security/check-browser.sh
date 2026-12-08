#!/usr/bin/env bash
set -Eeuo pipefail
trap 'echo "Native Coroot browser integration failed at line ${LINENO}" >&2' ERR

artifacts=${NATIVE_ARTIFACT_DIR:?NATIVE_ARTIFACT_DIR is required}
base=http://coroot-browser-fixture:18080
pid=$(cat "$artifacts/project.txt")
[[ -n "$pid" && -s "$artifacts/browser-plan.tsv" ]]
# The Playwright image ships Chromium but not the CLI package. Install the pinned
# CLI once, before any capture, with npm's own retries widened, so a registry
# error stops here with its own message and npm's log. Fetching it through npx
# on every capture failed on and off at the first one (platform#7320).
cli_dir=$(mktemp -d)
if ! npm install --no-save --no-audit --no-fund --no-package-lock \
  --fetch-retries=4 --fetch-retry-mintimeout=5000 --fetch-retry-maxtimeout=30000 \
  --prefix "$cli_dir" "playwright@${PLAYWRIGHT_VERSION}" >"$artifacts/playwright-install.log" 2>&1; then
  echo "Could not install playwright@${PLAYWRIGHT_VERSION} from the npm registry; see playwright-install.log" >&2
  exit 1
fi
playwright="$cli_dir/node_modules/.bin/playwright"
while IFS=$'\t' read -r dashboard_index id panel_count name; do
  screenshot="${artifacts}/dashboard-${dashboard_index}.png"
  har="${artifacts}/dashboard-${dashboard_index}.har"
  # A selector timeout exits the CLI before its HAR is flushed. Preserve one
  # actual rendered page and its full network evidence first, so a frontend
  # failure can be diagnosed without weakening the canvas requirement below.
  if [ "${dashboard_index}" = 1 ]; then
    DEBUG=pw:protocol "$playwright" screenshot --browser chromium \
      --lang en-US --viewport-size '1600,1200' --full-page --timeout 30000 --wait-for-timeout 10000 \
      --save-har "${artifacts}/dashboard-1-diagnostic.har" \
      "${base}/p/${pid}/dashboards/${id}?from=now-5m&to=now" \
      "${artifacts}/dashboard-1-diagnostic.png" 2>"${artifacts}/dashboard-1-protocol.log"
  fi
  # CLI only: no authored browser JavaScript and no local desktop automation.
  # The hosted runner's en-US@posix default is not a valid Intl language tag.
  "$playwright" screenshot --browser chromium \
    --lang en-US --viewport-size '1600,1200' --full-page --timeout 60000 \
    --wait-for-selector '.dashboard .grid-stack-item canvas' --wait-for-timeout 5000 \
    --save-har "${har}" --save-har-glob '**/api/project/**' \
    "${base}/p/${pid}/dashboards/${id}?from=now-5m&to=now" "${screenshot}"
  [ -s "${screenshot}" ]
  # Check the panel requests emitted by the actual browser page.
  node --input-type=module - "$har" "$panel_count" <<'NODE'
import { readFileSync } from 'node:fs';
const [, , file, expected] = process.argv;
const entries = JSON.parse(readFileSync(file, 'utf8')).log.entries;
const panels = entries.filter(entry => entry.request.url.includes('/panel/data'));
if (panels.length < Number(expected) || panels.some(entry => entry.response.status !== 200)) {
  throw new Error('The rendered dashboard did not load all expected panels successfully');
}
NODE
  printf 'Dashboard %s: %s; native panels=%s; screenshot=%s\n' \
    "$dashboard_index" "$name" "$panel_count" "${screenshot##*/}" >>"$artifacts/README.txt"
done <"$artifacts/browser-plan.tsv"
printf '%s\n' 'Native API persistence and browser capture completed. One-day trend panels lack fixture history.' >>"$artifacts/README.txt"
