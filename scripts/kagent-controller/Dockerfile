FROM ghcr.io/kagent-dev/kagent/controller:1.0.1@sha256:5d1c898971de419384144894c5406faaf88bcb34fdfd7698d071e9a757136318

COPY --chmod=0755 app /app
COPY --chmod=0644 LICENSE IMAGE-NOTICE /usr/share/licenses/kagent/

USER 65532:65532

# Match the controller chart's startup and readiness endpoint.
HEALTHCHECK --interval=30s --timeout=3s --start-period=30s \
  CMD ["wget", "-q", "-T", "2", "-O", "/dev/null", "http://127.0.0.1:8083/health"]
