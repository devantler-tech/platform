# Native kagent harnesses with the shared portfolio toolchain used by
# Agentic Engineer and Agent Improver:
#
# - gh for the GitHub API, jq and yq for JSON and YAML, and curl.
# - GNU coreutils in place of BusyBox's: the engineer's pre-flight scripts use
#   GNU `timeout` and `date` options.
# - Perl, which some of the monorepo's script tests run, and Node.js with npm
#   for the products and checks written in JavaScript.
# - Go, from an upstream release: the pre-flight scripts build Go guards whose
#   go.mod needs a newer Go than Alpine packages, and a run cannot download a
#   toolchain.
# - ksail and the Flux CLI, copied from their own release images, for the
#   products and checks that drive clusters and GitOps sources with them.
# - kubectl for the lane's read-only cluster view.
#
# The final stages supply the runtime-specific settings. The rebuilt adapters
# preserve the scheduler contract and run with the shared role tooling.
# Coding CLIs stay at their pinned versions.

# The Claude Code release the Claude harness installs. kagent's Claude adapter
# refuses to start unless Claude Code reports the release it was built for, so
# the adapter build and the install below both read this one value.
ARG CLAUDE_CODE_VERSION=2.1.354

# The Codex release the Codex harness installs, for the same reason: kagent's
# adapter refuses to start unless Codex reports the release it was built for.
ARG CODEX_VERSION=0.180.0

# kubectl, from the image the platform's own jobs and the cluster-reader proxy
# run, pinned by digest.
FROM docker.io/alpine/k8s:1.38.0@sha256:458c9a0c7d1d2b41405b932f03a55d0564b303d29ef65b6e7fbfdd0c989b47a9 AS kubectl

# Go's own release, pinned by digest; Renovate moves it. It must be at least
# the highest `go` line of devantler-tech/monorepo's Go guards (1.26.11 today).
FROM docker.io/library/golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS go-toolchain

FROM go-toolchain AS portfolio-memory-build
WORKDIR /src
COPY runtime-services/go.mod runtime-services/go.sum ./
RUN go mod download
COPY runtime-services/cmd/ ./cmd/
COPY runtime-services/internal/ ./internal/
RUN CGO_ENABLED=0 go test -mod=readonly ./... && \
    CGO_ENABLED=0 go build -mod=readonly -trimpath -o /kagent-portfolio-memory ./cmd/portfolio-memory

FROM scratch AS portfolio-memory
COPY --from=portfolio-memory-build /kagent-portfolio-memory /usr/local/bin/kagent-portfolio-memory
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/kagent-portfolio-memory"]
HEALTHCHECK NONE

FROM go-toolchain AS go

WORKDIR /src
COPY cmd/lane-state/ ./lane-state/
RUN CGO_ENABLED=0 GOTOOLCHAIN=local go -C ./lane-state build -mod=readonly -trimpath -o /lane-state .

FROM go AS kagent-source

# Use the controller publisher's source revision so the binaries agree with it on
# the scheduled invocation protocol. Their 1.1.1 base images below are the ones
# in the 1.1.1 chart's harness catalog.
ARG KAGENT_SOURCE_REVISION=1728858c3b60e94f5c637b3cd3227310f859ba94
# hadolint ignore=DL3018
RUN apk add --no-cache git
RUN git init -q /upstream && \
    git -C /upstream fetch -q --depth 1 https://github.com/kagent-dev/kagent.git "${KAGENT_SOURCE_REVISION}" && \
    git -C /upstream checkout -q FETCH_HEAD && \
    test "$(git -C /upstream rev-parse HEAD)" = "${KAGENT_SOURCE_REVISION}"
WORKDIR /upstream/go

FROM kagent-source AS native-claude
COPY scheduled-invocation.patch /tmp/scheduled-invocation.patch
COPY comparison-workspace.patch /tmp/comparison-workspace.patch
COPY workspace/workspace.go /upstream/go/harness/claude/internal/driver/workspace/workspace.go
# The adapter exits at start unless Claude Code reports the release named in
# the config the kagent controller sends it, and the controller names the one
# upstream's own image ships (2.1.285). That release cannot serve the lane's
# model, so the adapter checks for the release this image installs instead of
# the one the controller names. The telemetry gate the pin guards only delays
# a prompt and sends it anyway when it times out.
# The report of a run names its kagent session, which the driver passes on.
ARG CLAUDE_CODE_VERSION
RUN git -C /upstream apply --unidiff-zero --whitespace=error-all /tmp/scheduled-invocation.patch && \
    git -C /upstream apply --unidiff-zero --whitespace=error-all /tmp/comparison-workspace.patch && \
    sed -i "s/PinnedClaudeVersion *= \"2\\.1\\.285\"/PinnedClaudeVersion = \"${CLAUDE_CODE_VERSION}\"/" harness/claude/config/config.go && \
    grep -q "PinnedClaudeVersion = \"${CLAUDE_CODE_VERSION}\"" harness/claude/config/config.go && \
    sed -i "s/ExpectedVersion: cfg\.ExpectedClaudeVersion,/ExpectedVersion: config.PinnedClaudeVersion,/" harness/claude/internal/adapter/adapter.go && \
    grep -q "ExpectedVersion: config.PinnedClaudeVersion," harness/claude/internal/adapter/adapter.go && \
    sed -i 's/\(cmd\.Env = append(environment, .*\))$/\1, "LANE_KAGENT_SESSION="+turn.ContextID)/' harness/claude/internal/driver/process.go && \
    grep -q 'cmd\.Env = append(environment, .*, "LANE_KAGENT_SESSION="+turn\.ContextID)$' harness/claude/internal/driver/process.go && \
    CGO_ENABLED=0 go test -mod=readonly -run '^TestComparisonWorkspaceEndsWithTheProcess$' ./harness/claude/internal/driver && \
    CGO_ENABLED=0 go build -trimpath -o /kagent-claude ./harness/claude/cmd

FROM kagent-source AS native-codex
COPY codex-terminal-frame.patch /tmp/codex-terminal-frame.patch
# As with Claude Code above: the kagent controller names the Codex release that
# upstream's own image ships (0.161.0), which does not know the agents' model. The
# adapter checks for the release this image installs instead.
ARG CODEX_VERSION
RUN git -C /upstream apply --unidiff-zero --whitespace=error-all /tmp/codex-terminal-frame.patch && \
    sed -i "s/PinnedCodexVersion *= \"0\.161\.0\"/PinnedCodexVersion = \"${CODEX_VERSION}\"/" harness/codex/config/config.go && \
    grep -q "PinnedCodexVersion = \"${CODEX_VERSION}\"" harness/codex/config/config.go && \
    sed -i "s/ExpectedVersion: cfg\.ExpectedCodexVersion,/ExpectedVersion: config.PinnedCodexVersion,/" harness/codex/internal/adapter/adapter.go && \
    grep -q "ExpectedVersion: config.PinnedCodexVersion," harness/codex/internal/adapter/adapter.go && \
    CGO_ENABLED=0 go test -mod=readonly ./harness/codex/internal/driver && \
    CGO_ENABLED=0 go build -mod=readonly -trimpath -o /kagent-codex ./harness/codex/cmd

# The native harness, rebuilt so an Agent bound to a role store runs as its role
# with the role's memory held for each turn. The lane package is copied into
# kagent's module, so it builds with the A2A SDK kagent pins.
FROM kagent-source AS native-lane
COPY native-lane.patch /tmp/native-lane.patch
COPY lane/ ./adk/internal/lane/
RUN git -C /upstream apply --whitespace=error-all /tmp/native-lane.patch && \
    CGO_ENABLED=0 go build -trimpath -o /kagent-native ./adk/cmd

# ksail and the Flux CLI from their own release images, pinned by digest;
# Renovate moves them. Both binaries are static, so they run on Alpine.
FROM ghcr.io/devantler-tech/ksail:v7.222.2@sha256:f225c629c830a956761a48d61b11d3e460d87977a3808927f069fccb58cb18f1 AS ksail
FROM ghcr.io/fluxcd/flux-cli:v2.10.2@sha256:93ea80c999baa0638323fda24a74780ec74ae28c2866f8a1c8dfb39d0466122f AS flux

# What the repositories' own checks call, from the tools' release images. Kyverno stays at the version
# the checks use (.github/scripts/kyverno-version.sh). The website needs Node 26.15.1 or
# later, which install-tools.sh checks. Keep the Alpine release of the harness images: Node stops updating
# the images of an older one, and Renovate then goes on proposing the last one published.
FROM docker.io/library/node:26-alpine3.24@sha256:dd6f241b9c59c6b93629e3b597f4581a834bce342b9834a68cd6cb264abe113f AS node
# The npm inside the Node image can lag behind its own security fixes, so npm has its own pin.
ARG NPM_VERSION=12.2.3
RUN npm install --global "npm@${NPM_VERSION}"
FROM docker.io/alpine/helm:4.3.3@sha256:7a67b35df96f2ebc295072d4748a82853224c8ea70eed5aaddc107482d0589ba AS helm
FROM reg.kyverno.io/kyverno/kyverno-cli:v1.19.2@sha256:322ec5044d600930cb3af0e56dc33154a2d1d1fba58f4cadad3f47be7e78b11c AS kyverno
FROM docker.io/koalaman/shellcheck:v0.12.0@sha256:58f379f5dc85dd049c9795f66706745f7cf9c8638f5149f4a5b87c0d42de4149 AS shellcheck

# The plugin, fetched by its exact commit. Renovate moves the commit to the
# head of agent-plugins' main (.github/renovate.json), which only reviewed pull
# requests reach.
FROM ghcr.io/kagent-dev/kagent/claude-harness:1.1.1@sha256:3a0ef45ebf6bff25b39f5463f106197b6ce9fac19a9371450b7c19b02d76ec9c AS plugin
ARG AGENT_PLUGINS_COMMIT=0f10ee32ca85b87cbedf4147b0f6d191594e732b
COPY --chmod=0444 agent-plugin.json /tmp/agent-plugin.json
USER 0
# hadolint ignore=DL3018
RUN apk add --no-cache yq-go
USER 65532:65532
# The base image's unprivileged user fetches into /tmp, which it can write.
# The two package roots use the same reviewed files. Claude loads its original
# manifest. The other kagent harnesses load the Agent Plugins manifest and select
# the skills listed by their AgentTemplate.
RUN git init -q /tmp/src && \
    git -C /tmp/src fetch -q --depth 1 https://github.com/devantler-tech/agent-plugins.git "${AGENT_PLUGINS_COMMIT}" && \
    git -C /tmp/src checkout -q FETCH_HEAD && \
    test "$(git -C /tmp/src rev-parse HEAD)" = "${AGENT_PLUGINS_COMMIT}" && \
    source=/tmp/src/plugins/agentic-engineering && \
    native=/tmp/agent-plugins/agentic-engineering-native && \
    test -f "${source}/.claude-plugin/plugin.json" && \
    mkdir -p "${native}" && \
    cp -al "${source}" /tmp/agent-plugins/agentic-engineering && \
    cp -al "${source}/agents" "${source}/scripts" "${source}/skills" "${native}/" && \
    cp /tmp/agent-plugin.json "${native}/plugin.json" && \
    for role in agentic-engineer agent-improver; do \
        skill="${native}/skills/${role}" && \
        mkdir "${skill}" && \
        yq --front-matter=process 'pick(["name", "description"])' \
            "${native}/agents/${role}.agent.md" > "${skill}/SKILL.md" && \
        SKILL_ROLE="${role}" yq --front-matter=extract -e \
            '(.name == strenv(SKILL_ROLE)) and ((.description | length) >= 1) and ((.description | length) <= 1024)' \
            "${skill}/SKILL.md" >/dev/null || exit 1; \
    done

# Substrate mounts the package's files. The artifact has no runtime.
FROM scratch AS agent-plugin
COPY --from=plugin /tmp/agent-plugins/ /opt/agent-plugins/

FROM scratch AS tools
COPY --from=go-toolchain /usr/local/go /usr/local/go
COPY --from=ksail /ksail /usr/local/bin/ksail
COPY --from=flux /usr/local/bin/flux /usr/local/bin/flux
COPY --from=kubectl /usr/bin/kubectl /usr/local/bin/kubectl
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
COPY --from=helm /usr/bin/helm /usr/local/bin/helm
COPY --from=kyverno /ko-app/kubectl-kyverno /usr/local/bin/kyverno
COPY --from=shellcheck /bin/shellcheck /usr/local/bin/shellcheck

# Match the built-in kagent image in the 1.1.1 chart's harness catalog.
FROM ghcr.io/kagent-dev/kagent/golang-adk:1.1.1@sha256:6dbe1c41417233d03f1b69d8ce6dd386c7aeeef0b10a0ff657e9b37fe20c2c28 AS native

USER 0
# The rebuilt harness takes the base image's place at its entrypoint, and runs
# lane-state for each turn of an Agent bound to a role store.
COPY --from=native-lane /kagent-native /app
COPY --from=native-lane /upstream/LICENSE /usr/share/licenses/kagent/LICENSE
COPY --chmod=0644 NATIVE-HARNESS-NOTICE /usr/share/licenses/kagent/IMAGE-NOTICE
COPY --from=tools /usr/local/ /usr/local/
RUN --mount=type=bind,source=install-tools.sh,target=/tmp/install-tools.sh sh /tmp/install-tools.sh
COPY --from=go /lane-state /usr/local/bin/lane-state
# The read-only cluster view, as in the Claude image. The file holds no credential:
# a run reaches the view only when its egress policy names it.
RUN install -d -m 0755 /opt/kagent-lane
COPY --chmod=0644 kubeconfig /opt/kagent-lane/kubeconfig
ENV KUBECONFIG=/opt/kagent-lane/kubeconfig
USER 65532:65532
HEALTHCHECK NONE

FROM ghcr.io/kagent-dev/kagent/codex-harness:1.1.1@sha256:c7a7804c546b7a74821f1ada7aeb1e421bc0dcfb67bd57427f40009626e906a9 AS codex

USER 0
COPY --from=native-codex /kagent-codex /usr/local/bin/kagent-codex
COPY --from=native-codex /upstream/LICENSE /usr/share/licenses/kagent/LICENSE
COPY --chmod=0644 CODEX-HARNESS-NOTICE /usr/share/licenses/kagent/IMAGE-NOTICE
COPY --from=tools /usr/local/ /usr/local/
RUN --mount=type=bind,source=install-tools.sh,target=/tmp/install-tools.sh sh /tmp/install-tools.sh
# The base image ships Codex 0.161.0. A model that a release does not know runs on
# Codex's general settings instead of its own instructions, tools and context size,
# and says so only in Codex's log. gpt-6.2-sol needs 0.166.0 or later. The release
# installed here comes from the place the base image takes its own, and is checked
# against the release's published checksum.
ARG CODEX_VERSION
ARG CODEX_AMD64_SHA256=2cb8bcc392ab7d5a18e767bbd7350fbd88d499ada25d6ba7baaf33dc10b70cb2
ARG CODEX_ARM64_SHA256=bb96fb69894e0047233cb116a231cb14048c48245dd3a78cc4133925e5c580d8
ARG TARGETARCH
RUN case "${TARGETARCH}" in \
        amd64) platform="x86_64-unknown-linux-musl"; checksum="${CODEX_AMD64_SHA256}" ;; \
        arm64) platform="aarch64-unknown-linux-musl"; checksum="${CODEX_ARM64_SHA256}" ;; \
        *) echo "unsupported target architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac && \
    curl -fsSL --retry 5 --retry-all-errors --max-time 300 -o /tmp/codex.tar.gz \
        "https://github.com/openai/codex/releases/download/rust-v${CODEX_VERSION}/codex-package-${platform}.tar.gz" && \
    printf '%s  %s\n' "${checksum}" /tmp/codex.tar.gz >/tmp/codex.sha256 && \
    sha256sum -c /tmp/codex.sha256 && \
    rm -r /usr/local/codex-path /usr/local/codex-resources && \
    tar -xzf /tmp/codex.tar.gz -C /usr/local && \
    rm /tmp/codex.tar.gz /tmp/codex.sha256 && \
    test "$(/usr/local/bin/codex --version)" = "codex-cli ${CODEX_VERSION}"
RUN install -d -m 0755 /etc/codex /opt/kagent-lane
COPY --chmod=0644 codex-system.toml /etc/codex/config.toml
# Codex reads its requirements, the layer above the provider kagent names for
# each thread, only from this path. lane-state writes the file for a run that
# signs in with a ChatGPT plan and removes it for every other run, and Codex
# reads a missing file as no requirements.
RUN ln -s /tmp/codex-requirements.toml /etc/codex/requirements.toml
COPY --from=go /lane-state /usr/local/bin/lane-state
COPY --chmod=0755 codex /usr/local/sbin/codex
COPY --chmod=0644 lane-bootstrap /opt/kagent-lane/bootstrap
RUN install -d -m 0755 /opt/agent-plugins && \
    ln -s /data/kagent/agentic-engineering /opt/agent-plugins/agentic-engineering
COPY --chmod=0644 kubeconfig /opt/kagent-lane/kubeconfig
ENV KUBECONFIG=/opt/kagent-lane/kubeconfig
USER 65532:65532
RUN codex --version
HEALTHCHECK NONE

FROM ghcr.io/kagent-dev/kagent/claude-harness:1.1.1@sha256:3a0ef45ebf6bff25b39f5463f106197b6ce9fac19a9371450b7c19b02d76ec9c AS claude

USER 0
COPY --from=native-claude /kagent-claude /usr/local/bin/kagent-claude
COPY --from=native-claude /upstream/LICENSE /usr/share/licenses/kagent/LICENSE
COPY --chmod=0644 CLAUDE-HARNESS-NOTICE /usr/share/licenses/kagent/IMAGE-NOTICE
COPY --from=tools /usr/local/ /usr/local/
RUN --mount=type=bind,source=install-tools.sh,target=/tmp/install-tools.sh sh /tmp/install-tools.sh
# A COPY --chmod gives the folder it creates the file's mode too, so the folder comes first.
RUN install -d -m 0755 /opt/kagent-lane
COPY --chmod=0644 kubeconfig /opt/kagent-lane/kubeconfig
ENV KUBECONFIG=/opt/kagent-lane/kubeconfig
RUN test "$(kubectl config view -o jsonpath='{.contexts[0].context.cluster}')" = prod

COPY --from=plugin /tmp/agent-plugins/ /opt/agent-plugins/
# The base image ships Claude Code 2.1.285, which is too old for the lane's
# models: a model it does not support is refused, so every run falls to the
# fallback model. Claude Opus 5.6 needs 2.1.354 or later, the release installed
# here, from the place the base image takes its own, and checked against the
# release's published checksum.
ARG CLAUDE_CODE_VERSION
ARG CLAUDE_CODE_AMD64_SHA256=2bc73f664d12b392fbe6d492e6b947734dc0b23d8b957749bef34c728a02b092
ARG CLAUDE_CODE_ARM64_SHA256=d2d5cae70e2ccbcf85a6fa04b40b302c92d4aa22b26926f2162a3ddf9a72bc93
ARG TARGETARCH
RUN case "${TARGETARCH}" in \
        amd64) platform="linux-x64-musl"; checksum="${CLAUDE_CODE_AMD64_SHA256}" ;; \
        arm64) platform="linux-arm64-musl"; checksum="${CLAUDE_CODE_ARM64_SHA256}" ;; \
        *) echo "unsupported target architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac && \
    curl -fsSL --retry 3 --max-time 300 -o /usr/local/bin/claude \
        "https://downloads.claude.ai/claude-code-releases/${CLAUDE_CODE_VERSION}/${platform}/claude" && \
    printf '%s  %s\n' "${checksum}" /usr/local/bin/claude >/tmp/claude.sha256 && \
    sha256sum -c /tmp/claude.sha256 && rm /tmp/claude.sha256 && \
    chmod 0755 /usr/local/bin/claude && \
    case "$(/usr/local/bin/claude --version)" in \
        "${CLAUDE_CODE_VERSION} "*) ;; \
        *) echo "Claude Code is not ${CLAUDE_CODE_VERSION}" >&2; exit 1 ;; \
    esac
# The wrapper takes Claude Code's place on PATH, where the harness looks for it.
RUN mkdir -p /usr/local/libexec/claude-code && \
    mv /usr/local/bin/claude /usr/local/libexec/claude-code/claude
COPY --chmod=0755 claude /usr/local/bin/claude
COPY --chmod=0644 lane-bootstrap /opt/kagent-lane/bootstrap
COPY --from=go /lane-state /usr/local/bin/lane-state
COPY --chmod=0755 lane-redact /usr/local/bin/lane-redact
# Claude Code always loads this file, and no other settings can switch its hook off.
# Its folder comes first here too: unreadable, it would leave every run without the guard.
RUN install -d -m 0755 /etc/claude-code
COPY --chmod=0755 lane-helper-guard /usr/local/bin/lane-helper-guard
COPY --chmod=0644 claude-managed-settings.json /etc/claude-code/managed-settings.json
# The wrapper clones the monorepo with git and edits the plugin registry with jq.
RUN claude --version && git --version && jq --version && \
    test -f /opt/agent-plugins/agentic-engineering/.claude-plugin/plugin.json && \
    jq -e '."$schema" == "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json" and .name == "agentic-engineering"' \
        /opt/agent-plugins/agentic-engineering-native/plugin.json

# The base image's kagent user, home and entrypoint.
USER 65532:65532
HEALTHCHECK NONE
