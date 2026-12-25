FROM gcr.io/distroless/static-debian13@sha256:4c2cd1dee442c9a99924a378c7c126fac8fef14771579ef567c3f2bdd7a5122a
ARG TARGETARCH
COPY linux-${TARGETARCH}/inference-gateway /app/inference-gateway
COPY LICENSE.upstream /app/LICENSE
USER 65532:65532
ENTRYPOINT ["/app/inference-gateway"]
HEALTHCHECK --interval=30s --timeout=3s --start-period=60s --retries=3 CMD ["/app/inference-gateway", "--healthcheck"]
