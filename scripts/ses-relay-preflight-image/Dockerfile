FROM gcr.io/distroless/static-debian13:nonroot@sha256:e2e927ec666bae08560abb3c55d0659eceabb657f56b6782ab500a9fc7f555e3
COPY --chmod=0555 ses-relay-preflight /usr/local/bin/ses-relay-preflight
COPY licenses/ /usr/local/share/licenses/ses-relay-preflight/
USER 65532:65532
HEALTHCHECK NONE
ENTRYPOINT ["/usr/local/bin/ses-relay-preflight"]
