# kagent's Claude Code harness, as the kagent 1.0.0 release pins it, plus
# what the Agentic Engineer's runs use (devantler-tech/monorepo#4867, #4868):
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
# - kubectl and a kubeconfig for the lane's read-only cluster view (kubeconfig).
# - The whole agentic-engineering plugin at a pinned agent-plugins commit,
#   loaded by a `claude` wrapper until kagent loads it whole itself (claude).
#
# The harness binary, Claude Code and its pinned version are the base image's,
# unchanged.

# kubectl, from the image the platform's own jobs and the cluster-reader proxy
# run, pinned by digest.
FROM docker.io/alpine/k8s:1.37.2@sha256:7a82aeefea3d554a43a8676b137f2b88bae6c1fe11c13862b191b3a086cc28c0 AS kubectl

# Go's own release, pinned by digest; Renovate moves it. It must be at least
# the highest `go` line of devantler-tech/monorepo's Go guards (1.26.11 today).
FROM docker.io/library/golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS go

WORKDIR /src
COPY cmd/lane-state/ ./lane-state/
RUN CGO_ENABLED=0 go build -trimpath -o /lane-state \
    ./lane-state/archive.go ./lane-state/main.go ./lane-state/store.go

# ksail and the Flux CLI from their own release images, pinned by digest;
# Renovate moves them. Both binaries are static, so they run on Alpine.
FROM ghcr.io/devantler-tech/ksail:v7.216.91@sha256:c87b976dc60ed91511fd34c9ce483fe76d33e5739f7191fd4af938d0dfc20f29 AS ksail
FROM ghcr.io/fluxcd/flux-cli:v2.10.1@sha256:0253c5c82a8d98858f33dfe722afdfde83aa17dce05571f5846c26ea40d71b50 AS flux

# The plugin, fetched by its exact commit. Renovate moves the commit to the
# head of agent-plugins' main (.github/renovate.json), which only reviewed pull
# requests reach.
FROM ghcr.io/kagent-dev/kagent/claude-harness:1.0.0@sha256:54629b4e47ad08ab931ae815492d2533f4a3dd6ce007eda06863675afb4f99d2 AS plugin
ARG AGENT_PLUGINS_COMMIT=c814a8bb2db540e8d94105bdb0cbde0334dffdc9
COPY --chmod=0444 agent-plugin.json /tmp/agent-plugin.json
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
    cp /tmp/agent-plugin.json "${native}/plugin.json"

# util-linux's unshare for lane-bwrap, alone: its package would also replace other BusyBox tools that
# the engineer's scripts use. It needs nothing but the C library.
FROM ghcr.io/kagent-dev/kagent/claude-harness:1.0.0@sha256:54629b4e47ad08ab931ae815492d2533f4a3dd6ce007eda06863675afb4f99d2 AS unshare
USER 0
# hadolint ignore=DL3018
RUN apk add --no-cache util-linux-misc && unshare --version
USER 65532:65532

FROM ghcr.io/kagent-dev/kagent/claude-harness:1.0.0@sha256:54629b4e47ad08ab931ae815492d2533f4a3dd6ce007eda06863675afb4f99d2

USER 0
# Alpine's package index moves with the base image's release branch, and the
# published image is pinned by digest wherever it runs, so versions are not
# pinned here.
# hadolint ignore=DL3018
RUN apk add --no-cache bubblewrap coreutils curl github-cli jq nodejs npm perl socat yq-go && \
    gh --version && jq --version && yq --version && curl --version && \
    node --version && npm --version && perl -v && \
    case "$(timeout --version) $(date --version)" in \
      *'GNU coreutils'*' '*'GNU coreutils'*) ;; \
      *) echo 'BusyBox still shadows GNU timeout or date' >&2; exit 1 ;; \
    esac

COPY --from=go /usr/local/go /usr/local/go
# Nothing here relies on the image's ENV, since the Harness, not the image,
# decides a run's environment: Go is linked onto the default PATH, and
# GOTOOLCHAIN=local is set in Go's own go.env. It makes a guard that needs a
# newer Go fail at once with the version it needs, instead of trying a download
# the sandbox cannot make.
RUN ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/ && \
    sed -i 's/^GOTOOLCHAIN=.*/GOTOOLCHAIN=local/' /usr/local/go/go.env && \
    grep -qx 'GOTOOLCHAIN=local' /usr/local/go/go.env && \
    test "$(command -v go)" = /usr/local/bin/go && \
    test "$(env -u GOTOOLCHAIN go env GOTOOLCHAIN)" = local && \
    go version

COPY --from=ksail /ksail /usr/local/bin/ksail
COPY --from=flux /usr/local/bin/flux /usr/local/bin/flux
RUN ksail --version && flux --version

COPY --from=kubectl /usr/bin/kubectl /usr/local/bin/kubectl
# A COPY --chmod gives the folder it creates the file's mode too, so the folder comes first.
RUN install -d -m 0755 /opt/kagent-lane
COPY --chmod=0644 kubeconfig /opt/kagent-lane/kubeconfig
ENV KUBECONFIG=/opt/kagent-lane/kubeconfig
RUN kubectl version --client && \
    test "$(kubectl config view -o jsonpath='{.contexts[0].context.cluster}')" = prod

COPY --from=plugin /tmp/agent-plugins/ /opt/agent-plugins/
# Codex schedules can invoke the reviewed role by its skill name. Keep the
# role instructions intact and project only the standard skill metadata.
RUN native=/opt/agent-plugins/agentic-engineering-native && \
    for role in agentic-engineer agent-improver; do \
        skill="${native}/skills/${role}" && \
        mkdir "${skill}" && \
        yq --front-matter=process 'pick(["name", "description"])' \
            "${native}/agents/${role}.agent.md" > "${skill}/SKILL.md" && \
        SKILL_ROLE="${role}" yq --front-matter=extract -e \
            '(.name == strenv(SKILL_ROLE)) and ((.description | length) >= 1) and ((.description | length) <= 1024)' \
            "${skill}/SKILL.md" >/dev/null || exit 1; \
    done
# The wrapper takes Claude Code's place on PATH, where the harness looks for it.
RUN mkdir -p /usr/local/libexec/claude-code && \
    mv /usr/local/bin/claude /usr/local/libexec/claude-code/claude
COPY --chmod=0755 claude /usr/local/bin/claude
COPY --from=go /lane-state /usr/local/bin/lane-state
COPY --chmod=0755 lane-redact /usr/local/bin/lane-redact
# What the signed-in lane's wrapper needs: Claude Code's own command sandbox, with the shim that makes
# it work in gVisor in front of Alpine's bubblewrap, and the network report (devantler-tech/monorepo#4940).
COPY --chmod=0755 lane-bwrap /usr/local/bin/bwrap
COPY --from=unshare /usr/bin/unshare /usr/local/libexec/claude-code/unshare
COPY --chmod=0755 lane-network-check /usr/local/bin/lane-network-check
COPY --chmod=0644 signed-in-settings.json /opt/kagent-lane/signed-in-settings.json
# The wrapper clones the monorepo with git and edits the plugin registry with jq.
RUN claude --version && git --version && jq --version && \
    test -f /opt/agent-plugins/agentic-engineering/.claude-plugin/plugin.json && \
    jq -e '."$schema" == "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json" and .name == "agentic-engineering"' \
        /opt/agent-plugins/agentic-engineering-native/plugin.json

# The base image's kagent user, home and entrypoint.
USER 65532:65532
HEALTHCHECK NONE
