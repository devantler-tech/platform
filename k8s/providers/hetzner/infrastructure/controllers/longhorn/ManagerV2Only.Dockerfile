FROM docker.io/longhornio/longhorn-manager:v1.13.1@sha256:be2058261130ae5b8bbd58523374fe6bcba4aac8e7c353f5b3232fa159796622
COPY --chmod=0755 longhorn-manager /usr/local/sbin/longhorn-manager

USER 65532:65532
# Check the manager admission listener. Kubernetes keeps the chart's HTTPS readiness probe.
HEALTHCHECK --interval=30s --timeout=3s --start-period=30s \
    CMD ["/bin/bash", "-ec", "exec 3<>/dev/tcp/127.0.0.1/9502"]
