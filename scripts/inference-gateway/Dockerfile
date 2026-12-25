FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG TARGETARCH
COPY linux-${TARGETARCH}/inference-gateway /app/inference-gateway
COPY LICENSE.upstream /app/LICENSE
USER 65532:65532
ENTRYPOINT ["/app/inference-gateway"]
HEALTHCHECK --interval=30s --timeout=3s --start-period=60s --retries=3 CMD ["/app/inference-gateway", "--healthcheck"]
