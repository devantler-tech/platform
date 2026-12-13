#!/usr/bin/env bash
# Render a single-target native kubeconfig. Private keys remain in their files.
set +x
set -euo pipefail
[[ $# == 2 && ( "$2" == reader || "$2" == worker || "$2" == activator || "$2" == rollback ) ]] || exit 1
jq -cejS --arg role "$2" '
  . as $target | ($target.target_id+"-"+$role) as $identity
  | {apiVersion:"v1",kind:"Config",
     clusters:[{name:$target.target_id,cluster:{server:$target.endpoint,"certificate-authority-data":$target.ca_pem}}],
     contexts:[{name:$identity,context:{cluster:$target.target_id,user:$identity}}],
     "current-context":$identity,
     users:[{name:$identity,user:{"client-certificate":"client.crt","client-key":"client.key"}}]}
' "$1"
