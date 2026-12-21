FROM docker.io/valkey/valkey:9.0.1@sha256:546304417feac0874c3dd576e0952c6bb8f06bb4093ea0c9ca303c73cf458f63
ARG TARGETARCH
COPY --chmod=0555 linux-${TARGETARCH}/fleet-valkey-rotation /usr/local/bin/fleet-valkey-rotation
USER 65532:65532
HEALTHCHECK NONE
ENTRYPOINT ["/usr/local/bin/fleet-valkey-rotation"]
