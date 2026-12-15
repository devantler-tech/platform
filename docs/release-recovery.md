# Recover a missing GitHub release

Use **Publish Release Recovery** in this repository’s Actions tab when a stable version tag exists but its GitHub release is missing. The operation preserves the tag and source and leaves the latest-release selection unchanged.

1. Select the **main** branch and copy the incident record’s tag, full source SHA, original failed run ID, run attempt and immutable producer reference into the matching inputs.
2. First enable **offline-test**, leaving **confirm-publication** false. This builds the pinned recovery tool and checks that it refuses publication without a credential.
3. After the reviewed workflow and its required checks pass, run the same record on main with **confirm-publication** true and **offline-test** false.
4. Independently check the published release’s tag and source, the unchanged original tag, and the latest-release selection. Repeat the same recovery request: a matching publication must be a verified no-op, with no publish job. Record the outcomes on the original incident.

An unsupported, conflicting or incomplete observation stops recovery. The workflow uses its built-in
`GITHUB_TOKEN`, never a stored key or the platform-hosted token broker, and grants it per job. The read-only
inspect job admits the incident; for a missing release it then verifies that GitHub refuses its token at the
non-persisting writer-capability endpoint. Unexpected authorization, an unavailable service or an ambiguous
error stops before the publish job, the only job with Contents write, can start. The response is discarded
without being logged. The publish job rebuilds the same pinned source and must independently pass the same
permission boundary before inspecting drafts or publishing. The normal release queue serializes publication with
ordinary releases.

The recovery engine is from [.github v14.0.5](https://github.com/devantler-tech/.github/releases/tag/v14.0.5),
pinned to `8e2dfbd3f9249b76b58234189ccbbae98d11b32b`. It verifies the token's effective Contents write
capability rather than relying on user-role metadata, and publishes an admitted existing tag without sending an
unused tag-creation target. Updating it requires review of the new immutable source, the boundary tests and the
regenerated offline fixture. Run `bash scripts/generate-release-recovery-fixture.sh` after changing the
production workflow; it updates the marked credential-free job in `ci.yaml`. Do not edit that generated section.
The separate default-off CI job runs the shipped condition and refusal controls, including
`scripts/tests/test-release-writer-refusal.sh`.

The temporary **enable-recovery** rollout flag was retired after both captured recoveries and their no-write
reruns were independently verified under [.github#603](https://github.com/devantler-tech/.github/issues/603).
Explicit **confirm-publication** remains off by default and is required for publication. **offline-test** is
also off by default; when selected, it runs only the credential-free check, even if confirmation is also
selected. With both false, no job runs.
