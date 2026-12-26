FROM ghcr.io/coroot/coroot-node-agent:1.38.6@sha256:3c95f37e0323e2bb183dd8db69aeec1c179e8cf36a1ed85cd371c5bf77337f01

COPY --chmod=0755 coroot-node-agent /usr/bin/coroot-node-agent
# The node agent loads eBPF programs and reads every host process, so it keeps the upstream image's
# root identity (its config User is empty) instead of naming a non-root USER here.
# checkov:skip=CKV_DOCKER_3:The eBPF node agent keeps the upstream image's root identity by design.
# Kubernetes never runs an image health check, so this image declares none.
HEALTHCHECK NONE
