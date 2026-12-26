FROM ghcr.io/kagent-dev/kagent/controller:1.1.1@sha256:3da84fec87b638a48eb85ca42486f39420285f1db09f47f02ddc347983428e17

COPY --chmod=0755 app /app
COPY --chmod=0644 LICENSE IMAGE-NOTICE /usr/share/licenses/kagent/

USER 65532:65532

# Match the controller chart's startup and readiness endpoint.
HEALTHCHECK --interval=30s --timeout=3s --start-period=30s \
  CMD ["wget", "-q", "-T", "2", "-O", "/dev/null", "http://127.0.0.1:8083/health"]
