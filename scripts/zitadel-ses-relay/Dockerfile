FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --chmod=0555 zitadel-ses-relay /usr/local/bin/zitadel-ses-relay
COPY licenses/ /usr/local/share/licenses/zitadel-ses-relay/
USER 65532:65532
HEALTHCHECK --interval=10s --timeout=2s --start-period=3s CMD ["/usr/local/bin/zitadel-ses-relay", "--healthcheck"]
ENTRYPOINT ["/usr/local/bin/zitadel-ses-relay"]
