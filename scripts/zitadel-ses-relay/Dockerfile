FROM gcr.io/distroless/static-debian13:nonroot@sha256:e2e927ec666bae08560abb3c55d0659eceabb657f56b6782ab500a9fc7f555e3
COPY --chmod=0555 zitadel-ses-relay /usr/local/bin/zitadel-ses-relay
COPY licenses/ /usr/local/share/licenses/zitadel-ses-relay/
USER 65532:65532
HEALTHCHECK --interval=10s --timeout=2s --start-period=3s CMD ["/usr/local/bin/zitadel-ses-relay", "--healthcheck"]
ENTRYPOINT ["/usr/local/bin/zitadel-ses-relay"]
