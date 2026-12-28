FROM docker.io/library/node:26-bookworm@sha256:a5ad957cf0f92452b28bf3bdc9ef1094070a18408402d3cdd6f5afd38ceb6413 AS frontend
WORKDIR /src/front
COPY front/package.json front/package-lock.json ./
RUN npm ci
COPY front/ ./
RUN npm run build-prod

FROM docker.io/library/golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS builder
RUN apt-get update && apt-get install --yes --no-install-recommends liblz4-dev=1.9.4-1 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend /src/static ./static
RUN go test ./...
ARG VERSION=unknown
RUN go build -mod=readonly -ldflags "-X main.version=$VERSION" -o /out/coroot .

FROM ghcr.io/coroot/coroot:1.30.4@sha256:7cf605c73046049aac1562fb8b00732b707d91e050122e318b6a334cd093b440
COPY --from=builder --chmod=0755 /out/coroot /usr/bin/coroot
# Restate the upstream image's own non-root identity; its config User is 65534:65534.
USER 65534:65534
# Kubernetes never runs an image health check, so this image declares none.
HEALTHCHECK NONE
RUN ["/usr/bin/coroot", "--help"]
