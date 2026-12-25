FROM docker.io/longhornio/longhorn-instance-manager:v1.13.1@sha256:1f256889ea26ffa322b27aabe0bcec85d68d4f886b9b1b724784b9009f65e857
COPY --chmod=0755 longhorn-instance-manager /usr/local/bin/longhorn-instance-manager
ENV LONGHORN_PLATFORM_V1_RETIREMENT=1
# The managed Kubernetes Pod must declare its storage runtime identity explicitly.
USER 65532:65532
HEALTHCHECK --interval=15s --timeout=10s --start-period=15s CMD ["/usr/local/bin/instance-manager-liveness-probe", "--timeout", "8"]
