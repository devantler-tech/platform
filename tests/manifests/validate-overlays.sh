#!/usr/bin/env bash
set -euo pipefail

ksail --version
ksail workload validate
echo 'PASS: local workload overlay'
ksail --config ksail.prod.yaml workload validate
echo 'PASS: production workload overlay'
