FROM docker.io/library/golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS builder
ENV GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
COPY third_party/docker-credential-acr-env/ ./third_party/docker-credential-acr-env/
RUN go mod download && go mod verify
COPY . .
RUN timeout 900s go test -mod=readonly -race ./pkg/controllers/report/resource ./pkg/controllers/report/aggregate ./pkg/webhooks/resource/validation \
    && timeout 300s go test -mod=readonly -race ./cmd/internal/... ./pkg/image/... ./pkg/tracing/... ./pkg/metrics/... \
        github.com/chrismellard/docker-credential-acr-env/pkg/...
# Upstream code is not ours to restyle: only lines the hotfix patch changes can fail this gate.
# Include every Go package changed by the runtime patch, including its local replacement module.
RUN GOWORK=/tmp/reports-lint.work go work init . ./third_party/docker-credential-acr-env \
    && GOBIN=/usr/local/bin go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 \
    && GOWORK=/tmp/reports-lint.work timeout 900s golangci-lint run --timeout=14m --new-from-patch=reports-watch-plan.patch \
        ./pkg/controllers/report/resource/... ./cmd/internal/... \
        ./third_party/docker-credential-acr-env/pkg/...
ARG VERSION=unknown
# Keep the symbol table so the executable scan can tell linked packages from
# findings that only name a module; omit only DWARF debug information.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -mod=readonly -buildvcs=true -trimpath \
    -ldflags="-w -X github.com/kyverno/kyverno/pkg/version.BuildVersion=${VERSION}" \
    -o /out/reports-controller ./cmd/reports-controller \
    && test "$(go version /out/reports-controller)" = "/out/reports-controller: go${GOLANG_VERSION}" \
    && go version -m /out/reports-controller > /tmp/reports-build-info \
    && awk '$1 == "mod" && $2 == "github.com/kyverno/kyverno" && $3 == "v1.19.2+dirty" {module++} \
      $1 == "build" && $2 == "vcs.revision=e63308f1e16c05cd009ac4864be6ec25c66b49be" {revision++} \
      END {exit(module != 1 || revision != 1)}' /tmp/reports-build-info
RUN go list -mod=readonly -deps ./cmd/reports-controller > /tmp/reports-packages \
    && if grep -Eq '^golang.org/x/crypto/openpgp(/|$)' /tmp/reports-packages; then \
         echo 'Unsafe OpenPGP package in reports runtime'; exit 1; \
       else test "$?" -eq 1; fi
# The findings pipeline below must fail when any of its stages fails, not only the last one.
SHELL ["/bin/bash", "-o", "pipefail", "-c"]
# Only this exact module record is accepted, with the same adjudication and removal as
# scripts/tests/tenant-webapp-admission/.govulncheck-allow.txt (platform#5154): Go's
# GO-2025-3615 record names no fixed version, while Kyverno's advisory affects only releases
# before 1.13.4. The list must match exactly: another advisory fails the build, and so does an
# empty list, because that means the report was not read or a record needs removing here.
RUN GOBIN=/usr/local/bin go install golang.org/x/vuln/cmd/govulncheck@v1.8.0 \
    && timeout 600s govulncheck ./cmd/reports-controller \
    && timeout 300s govulncheck -mode=binary -format json /out/reports-controller > /tmp/binary-scan.json \
    && grep -Eq '"scan_level": *"symbol"' /tmp/binary-scan.json \
    && timeout 300s govulncheck -mode=extract /out/reports-controller > /tmp/binary-extract.json \
    && grep -Eq '"pkgSymbols": *\[[^]]+\]' /tmp/binary-extract.json \
    && grep -Eo '"osv": *"[^"]+"' /tmp/binary-scan.json | grep -Eo 'GO-[0-9]+-[0-9]+' | sort -u > /tmp/binary-findings \
    && cat /tmp/binary-findings \
    && test "$(tr '\n' ' ' < /tmp/binary-findings)" = 'GO-2025-3615 '

FROM reg.kyverno.io/kyverno/reports-controller:v1.19.2@sha256:5fb6d3e738050dbce84f60ecabaede7665fbe0578d07c1e8c912443b035e79c3
COPY --from=builder --chmod=0755 /out/reports-controller /ko-app/reports-controller
# Restate the upstream image's own non-root identity; its config User is 65532.
USER 65532
# Kubernetes never runs an image health check, so this image declares none.
HEALTHCHECK NONE
RUN ["/ko-app/reports-controller", "--help"]
