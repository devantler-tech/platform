#!/usr/bin/env bash
# Say why KSail could not create the Stage cluster, without publishing its output.
# Usage: describe-stage-provisioning-failure.sh <ksail-log> <exit-status>
# KSail's log can hold addresses, server names and credentials. Every line printed
# here is a fixed sentence from this file; nothing is copied from the log.
set +x
set -euo pipefail

if [[ $# != 2 || ! -f $1 || ! $2 =~ ^[0-9]+$ ]]; then
  echo 'Usage: describe-stage-provisioning-failure.sh <ksail-log> <exit-status>' >&2
  exit 2
fi

# Rows are "table|text in KSail's log|sentence". The texts come from KSail v7.225.12 and Hetzner's error codes.
#   step     a progress line; the last one in the log is the step KSail had reached
#   kind     a specific failure; the last line that holds one decides, first row first
#   general  a broad failure, used only when no specific one is in the log
LC_ALL=C awk '
  FNR == NR {
    split($0, row, "|")
    if (row[1] == "step")    { steps++;    stepText[steps] = row[2];       stepSays[steps] = row[3] }
    if (row[1] == "kind")    { kinds++;    kindText[kinds] = row[2];       kindSays[kinds] = row[3] }
    if (row[1] == "general") { generals++; generalText[generals] = row[2]; generalSays[generals] = row[3] }
    next
  }
  {
    for (i = 1; i <= steps; i++)    if (index($0, stepText[i]))    { step = stepSays[i]; break }
    for (i = 1; i <= kinds; i++)    if (index($0, kindText[i]))    { kind = kindSays[i]; break }
    for (i = 1; i <= generals; i++) if (index($0, generalText[i])) { general = generalSays[i]; break }
  }
  END {
    print "Last step KSail reached: " (step ? step : "none that this check recognises") "."
    if (!kind) kind = general
    print "Kind of failure: " (kind ? kind : "not on the list of known failures") "."
  }
' - "$1" <<'ROWS'
step|Creating infrastructure resources...|creating the network, firewall and placement group
step|Checking server type availability...|checking that the server types are available
step|Ensuring Talos snapshot image...|preparing the Talos image
step|node(s)...|creating the servers
step|Waiting for Talos API on|waiting for Talos to answer on the new servers
step|Applying machine configuration to nodes...|sending the machine configuration to the servers
step|Waiting for installation and automatic reboot|waiting for Talos to install and restart the servers
step|Detaching ISOs and rebooting nodes...|restarting the servers from disk
step|Waiting for nodes to be reachable after reboot...|waiting for the servers to come back after a restart
step|Bootstrapping etcd|starting etcd
step|to be ready for bootstrap...|waiting for the first control plane before starting etcd
step|Waiting for Kubernetes to be ready...|waiting for Kubernetes to answer
step|Fetching and saving kubeconfig...|fetching the Kubernetes access file
step|Waiting for cluster to be ready...|waiting for the whole cluster to be ready
step|Successfully created Talos cluster|installing components on the running cluster
kind|timeout waiting for Talos API on|a timeout while waiting for Talos to answer on a new server
kind|to become reachable after install|a timeout while waiting for a server to come back after the install
kind|timeout waiting for node to be ready after installation|a timeout while waiting for the first control plane after the install
kind|timeout waiting for Kubernetes to be ready|a timeout while waiting for Kubernetes
kind|cluster readiness check failed|the cluster did not become ready
kind|failed to bootstrap cluster|etcd could not be started
kind|failed to save kubeconfig|the Kubernetes access file could not be fetched or saved
kind|failed to apply config|the machine configuration was refused or could not be sent
kind|talos snapshot build failed|the Talos image could not be built
kind|failed to ensure Talos snapshot|the Talos image could not be prepared
kind|server type unavailable in all configured locations|the server type is not available
kind|server creation failed in all locations|no location could create a server
kind|resource_limit_exceeded|a Hetzner project limit was reached
kind|rate_limit_exceeded|Hetzner limited the number of requests
kind|failed to prepare Hetzner network|the network could not be prepared
kind|failed to create firewall|the firewall could not be created
kind|failed to create placement group|the placement group could not be created
kind|cluster already exists|a cluster with this name already exists
kind|wait for node readiness after CNI install|the nodes were not ready after the network plugin was installed
kind|wait for API server stability|the Kubernetes API was not stable
kind|wait for all nodes to be ready and schedulable|not all nodes became ready
kind|wait for kube-system DaemonSets to be ready|the system pods did not become ready
general|context deadline exceeded|a timeout that KSail did not explain further
general|i/o timeout|a network timeout
general|connection refused|a refused connection
ROWS

case "$2" in
  124) echo 'KSail did not fail by itself: the 30-minute limit of this script stopped it.' ;;
  137) echo 'KSail was killed: it ignored the 30-minute limit, or the runner ended it.' ;;
  *) echo 'KSail stopped with an error of its own, within the 30-minute limit.' ;;
esac
