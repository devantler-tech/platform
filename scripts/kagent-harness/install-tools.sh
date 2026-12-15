#!/bin/sh
set -eu

# Install from the pinned base image's Alpine release. Each final image
# runs by its signed digest.
apk add --no-cache bubblewrap coreutils curl github-cli jq nodejs npm perl procps-ng socat yq-go
gh --version
jq --version
yq --version
curl --version
node --version
npm --version
perl -v
case "$(timeout --version) $(date --version)" in
  *'GNU coreutils'*' '*'GNU coreutils'*) ;;
  *)
    echo 'BusyBox still shadows GNU timeout or date' >&2
    exit 1
    ;;
esac

# The harness controls the runtime environment. Set the toolchain directory
# and Go's no-download preference in the image.
ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/
sed -i 's/^GOTOOLCHAIN=.*/GOTOOLCHAIN=local/' /usr/local/go/go.env
grep -qx 'GOTOOLCHAIN=local' /usr/local/go/go.env
test "$(command -v go)" = /usr/local/bin/go
test "$(env -u GOTOOLCHAIN go env GOTOOLCHAIN)" = local
go version
ksail --version
flux --version
kubectl version --client
