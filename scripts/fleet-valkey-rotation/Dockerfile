FROM docker.io/valkey/valkey:9.2.2@sha256:4f4df4329a2987d49cc51196136f523cbba2f8bd331cca23a7d85ca058e2d28d
ARG TARGETARCH
COPY --chmod=0555 linux-${TARGETARCH}/fleet-valkey-rotation /usr/local/bin/fleet-valkey-rotation
USER 65532:65532
HEALTHCHECK NONE
ENTRYPOINT ["/usr/local/bin/fleet-valkey-rotation"]
