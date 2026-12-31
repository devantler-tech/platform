#!/bin/sh
set -eu

# Install from the pinned base image's Alpine release. Each final image
# runs by its signed digest.
apk add --no-cache bubblewrap coreutils curl flock github-cli grep jq libatomic libstdc++ openssl perl perl-utils procps-ng socat yq-go
# npm runs no package's install scripts unless a command asks for them, for example with
# npm rebuild --ignore-scripts=false <package>.
ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm
ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
npm config set --location=global ignore-scripts=true
test "$(npm config get ignore-scripts)" = true
gh --version
jq --version
yq --version
curl --version
node --version
# The website refuses an older Node, so a run could not check a change to it.
node -e 'const [major, minor, patch] = process.versions.node.split(".").map(Number);
  process.exit(major === 26 && (minor > 15 || (minor === 15 && patch >= 1)) ? 0 : 1);' || {
  echo "Node $(node --version) is not 26.15.1 or later within Node 26" >&2
  exit 1
}
npm --version
perl -v
shasum -a 256 /etc/alpine-release
# The monorepo's submodule-init.sh locks with options that only util-linux's flock has.
flock -E 75 -w 1 /etc/alpine-release true
# Most of the monorepo's submodules have SSH addresses. A sandbox has no ssh, and its gateway
# signs in over https only.
printf '[url "https://github.com/"]\n\tinsteadOf = git@github.com:\n' >>/etc/gitconfig
test "$(git ls-remote --get-url git@github.com:devantler-tech/platform.git)" = https://github.com/devantler-tech/platform.git
case "$(timeout --version) $(date --version)" in
  *'GNU coreutils'*' '*'GNU coreutils'*) ;;
  *)
    echo 'BusyBox still shadows GNU timeout or date' >&2
    exit 1
    ;;
esac
case "$(grep --version)" in
  'grep (GNU grep) '*) ;;
  *)
    echo 'BusyBox still shadows GNU grep' >&2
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
helm version
kyverno version
openssl version
shellcheck --version
