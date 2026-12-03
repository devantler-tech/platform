FROM gcr.io/distroless/static-debian13:nonroot@sha256:e2e927ec666bae08560abb3c55d0659eceabb657f56b6782ab500a9fc7f555e3
COPY --chmod=0555 alert-publisher /usr/local/bin/alert-publisher
COPY licenses/ /usr/local/share/licenses/alert-publisher/
USER 65532:65532
HEALTHCHECK NONE
ENTRYPOINT ["/usr/local/bin/alert-publisher"]
