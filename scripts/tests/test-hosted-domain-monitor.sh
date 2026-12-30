#!/usr/bin/env bash
# Run the rendered command on disposable public certificates. No keys are kept.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
kubectl kustomize scripts/tests/hosted-domain/corner-bakery |
  yq -N -o=json 'select(.kind == "CronJob" and .metadata.name == "hosted-corner-bakery")' >"$work/job"
jq -es '
  length == 1 and (.[0] |
    .metadata.namespace == "kube-system" and
    .metadata.labels["platform.devantler.tech/hosted-project"] == "corner-bakery" and
    .spec.schedule == "7,37 * * * *" and .spec.suspend != true and
    .spec.failedJobsHistoryLimit >= 1 and
    (.spec.jobTemplate.spec | .backoffLimit == 0 and .activeDeadlineSeconds == 180 and
      (.template.spec | .automountServiceAccountToken == false and
        .volumes == [{name:"certificate", secret:{secretName:"hosted-corner-bakery",optional:true,
          items:[{key:"tls.crt",path:"tls.crt"}]}}] and
        .containers[0].volumeMounts == [{name:"certificate",mountPath:"/run/certificate",readOnly:true}] and
        .containers[0].env == [{name:"DOMAIN",value:"bakery.example"}])))
' "$work/job" >/dev/null
command=$(jq -er '.spec.jobTemplate.spec.template.spec.containers[0].command[2]' "$work/job")
export DOMAIN=bakery.example
check() {
  sh -c "${command//\/run\/certificate/$work}" >"$work/log" 2>&1
}
refused() {
  if check; then
    echo "Expected the monitor to fail for $1" >&2
    exit 1
  fi
}
issue() {
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days "$1" \
    -subj '/CN=example' -addext "subjectAltName=$2" -keyout /dev/null -out "$work/tls.crt" 2>/dev/null
}

refused 'no certificate yet'
printf 'broken\n' >"$work/tls.crt"
refused 'an unreadable certificate'
issue 90 "DNS:$DOMAIN"
refused 'only the apex'
issue 90 "DNS:www.$DOMAIN"
refused 'only www'
# Not 14: OpenSSL versions differ on a certificate that ends in exactly two weeks.
issue 13 "DNS:$DOMAIN,DNS:www.$DOMAIN"
refused 'a renewal due within two weeks'
issue 90 "DNS:$DOMAIN,DNS:www.$DOMAIN"
check || {
  cat "$work/log"
  exit 1
}
echo 'The certificate monitor accepts both names and warns before expiry.'
