FROM docker.io/valkey/valkey:9.2.1@sha256:1b0f8bddc9e92cfb06880738844dcfab84133c7b6a4825f5379cfcd7b8d53c70
ARG TARGETARCH
COPY --chmod=0555 linux-${TARGETARCH}/fleet-valkey-rotation /usr/local/bin/fleet-valkey-rotation
USER 65532:65532
HEALTHCHECK NONE
ENTRYPOINT ["/usr/local/bin/fleet-valkey-rotation"]
