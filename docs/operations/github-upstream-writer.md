# kagent upstream GitHub writes

The staged writer is an opt-in exception to the App-only external write path in
monorepo ADR 0020. Review the exception before enabling it. Keep Botantler and the
internal broker as-is. The classic PAT is never a fallback for failed `gh` or Git
requests, never travels through the actor gateway, and is mounted only by the
dedicated writer. The writer accepts four explicit operations, not GitHub URLs.

| Operation | Required fields beyond `repo`, `operation` and `body` |
| --- | --- |
| `create_issue` | `title` |
| `create_pull_request` | `title`, `base`, `head` (branch name on the reviewed fork) |
| `reply` | `number` (issue or PR number) |
| `reply_to_review_comment` | `number` (PR number), `comment_id` (GitHub review-comment ID) |

The current allowlist is `longhorn/cli`, `longhorn/longhorn` and
`longhorn/longhorn-manager`. New projects require a reviewed `repos.json` entry
with the canonical public repository name and immutable repository ID. A PR
requires an approved public fork whose GitHub parent is the destination repo.
The writer checks this without the PAT. Keep the normal upstream authorization,
AI disclosure, and private review workflow; a maintainer comment does not grant
permission to write or to add a destination. PRs open as drafts. Write and
update branch commits using the separately authorized fork identity, not this
PAT. GitHub's native readiness transition stays with the maintainer or another
approved route. The writer cannot edit, reopen, close, approve or merge PRs, post
reviews, push code, or write to a fork. A personal fork outside Botantler's
installation needs its owner or a separately scoped App to prepare the branch.

## Activation and rollback

1. Review the implementation, the initial target list, and the ADR exception.
   Test the writer against a fake GitHub server with
   `go test -race ./scripts/github-upstream-writer` (cgo required).
2. Build the binary from the reviewed source (`CGO_ENABLED=0 go build -trimpath
   -o github-upstream-writer ./scripts/github-upstream-writer`). Package it
   using `scripts/github-upstream-writer/Dockerfile`, with the binary in the
   build context, and publish through the approved signed-image process. Pin
   the verified image digest in `deployment.yaml`; do not deploy `:unpublished`.
3. An operator provisions the classic PAT under the `secret` KV v2 mount at
   `infrastructure/github/classic-personal-access-tokens/kagent-upstream`,
   field `token`. Separately provision a random gateway proof (at least 32
   characters) at `infrastructure/github/upstream-writer/kagent-gate`, field
   `key`. Do not paste either value into a session, a terminal argument, Git,
   or a run report. The gate-reader policy cannot read the PAT.
4. Add `upstream-writer/` to the production agents overlay with the writer
   initially scaled to zero. Confirm both namespaced SecretStores and their
   ExternalSecrets report `Ready` without inspecting Secret data. Then scale
   the writer to one through GitOps and verify readiness. Append
   `name: github-upstream-writer` to `spec.egressPolicyRefs` on one approved
   Agentic Engineer `Agent` for the pilot, not its shared provider template or
   the Improver. Verify the gateway overwrites a caller-supplied proof header
   for that actor and that an unbound actor cannot reach or invoke the writer.
5. Verify a dry rejection from the bound actor (unlisted repo, unexpected
   operation), then test one maintainer-approved, disclosed write. Confirm the
   new artifact as `devantler` and confirm ordinary GitHub API/Git requests
   still use Botantler. Expand only to reviewed actors after the pilot.

The route receives `POST /v1/submit` with `Content-Type: application/json` on the
in-cluster origin from the `EgressPolicy`. The gateway supplies the proof;
the actor sends the request body and, if needed, a placeholder for the proof
header. A successful response contains only the GitHub ID, optional number, and
artifact URL. After a failed or ambiguous write, inspect the upstream artifact
with the existing read path before retrying. A failed public repository check,
including GitHub's anonymous rate limit, fails closed.

For rollback, remove the Agent binding and scale the writer to zero. Revoke the
PAT immediately if exposure is suspected. Credential file changes take effect
on writer restart; rotate the gateway proof on both sides before resuming.
