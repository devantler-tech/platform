#!/usr/bin/env bash
# Say why KSail could not create the Stage cluster, without publishing its output.
# Usage: describe-stage-rehearsal-failure.sh <ksail-log> <exit-status>
# KSail's log can hold addresses, server names and credentials. Every line printed
# here is a fixed sentence from this file; nothing is copied from the log.
set +x
set -euo pipefail

if [[ $# != 2 || ! -f $1 || ! $2 =~ ^[0-9]+$ ]]; then
  echo 'Usage: describe-stage-rehearsal-failure.sh <ksail-log> <exit-status>' >&2
  exit 2
fi

case "$2" in
  124) limit='KSail did not fail by itself: the 30-minute limit of this script stopped it.' ;;
  125 | 126 | 127) limit='KSail did not run: the command could not be started.' ;;
  137) limit='KSail was killed: it ignored the 30-minute limit, or the runner ended it.' ;;
  *) limit='KSail stopped with an error of its own, within the 30-minute limit.' ;;
esac

# Rows are "table|text in KSail's log|sentence". The texts come from KSail v7.225.12, the readiness
# checks of the Talos version it uses, and Hetzner's error codes.
#   step   a progress line; the last one is the step KSail had reached, and it clears earlier failures
#   code   a Hetzner error code, which says more than the KSail error around it
#   kind   a failure KSail names
#   broad  a failure that says little, used only when no other one is known
# A line about a failure that KSail tries again or accepts is not the reason. The code of the last
# try is kept, because KSail leaves it out when all tries have failed.
LC_ALL=C awk '
  function find(table,   i) {
    for (i = 1; i <= count[table]; i++) if (index($0, text[table, i])) return says[table, i]
    return ""
  }
  FNR == NR {
    split($0, row, "|")
    count[row[1]]++
    text[row[1], count[row[1]]] = row[2]
    says[row[1], count[row[1]]] = row[3]
    next
  }
  index($0, "; continuing, because ") { next }
  index($0, ". Retrying in ") { if (found = find("code")) retried = found; next }
  found = find("step") {
    if (found != step) retried = ""
    step = found
    kind = broad = ""
    next
  }
  {
    found = find("code")
    if (!found && index($0, "all retry attempts failed")) found = retried
    if (!found) found = find("kind")
    if (found) kind = found
    if (found = find("broad")) broad = found
  }
  END {
    print "Last step KSail reached: " (step ? step : "none that this check recognises") "."
    # A stopped KSail names no reason of its own, so a failure in its log is not the reason either.
    if (stopped == 1) exit
    if (!kind) kind = broad
    print "Kind of failure: " (kind ? kind : "not on the list of known failures") "."
  }
' stopped="$([[ $2 =~ ^(12[4-7]|137)$ ]] && echo 1 || echo 0)" - "$1" <<'ROWS'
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
step|etcd to be healthy: |waiting for etcd to be healthy
step|etcd members to be consistent across nodes: |waiting for the etcd members to agree with each other
step|etcd members to be control plane nodes: |checking that only control planes run etcd
step|apid to be ready: |waiting for the Talos API on every server
step|all nodes memory sizes: |checking the memory of the servers
step|all nodes disk sizes: |checking the disks of the servers
step|no diagnostics: |waiting for Talos to report no problems
step|kubelet to be healthy: |waiting for the kubelet on every server
step|all nodes to finish boot sequence: |waiting for every server to finish starting
step|all k8s nodes to report: |waiting for every server to join Kubernetes
step|all control plane static pods to be running: |waiting for the control plane pods
step|all control plane components to be ready: |waiting for the control plane components
step|Successfully created Talos cluster|installing components on the running cluster
code|resource_limit_exceeded|a Hetzner project limit was reached
code|rate_limit_exceeded|Hetzner limited the number of requests
code|resource_unavailable|Hetzner had no free servers of this type
code|placement_error|Hetzner could not place the servers apart from each other
kind|timeout waiting for Talos API on|a timeout while waiting for Talos to answer on a new server
kind|to become reachable after install|a timeout while waiting for a server to come back after the install
kind|timeout waiting for node to be ready after installation|a timeout while waiting for the first control plane after the install
kind|timeout waiting for Kubernetes to be ready|a timeout while waiting for Kubernetes
kind|cluster readiness check failed|the cluster did not become ready
kind|failed to bootstrap cluster|etcd could not be started
kind|failed to save kubeconfig|the Kubernetes access file could not be fetched or saved
kind|failed to apply config|the machine configuration was refused or could not be sent
kind|failed waiting for Talos API|Talos did not answer on a new server
kind|talos snapshot build failed|the Talos image could not be built
kind|failed to ensure Talos snapshot|the Talos image could not be prepared
kind|server type not found|Hetzner does not offer this server type
kind|server creation failed in all locations|no location could create a server
kind|failed to prepare Hetzner network|the network could not be prepared
kind|failed to create firewall|the firewall could not be created
kind|failed to create placement group|the placement group could not be created
kind|cluster already exists|a cluster with this name already exists
kind|Cilium installation failed|the network plugin could not be installed
kind|wait for node readiness after CNI install|the nodes were not ready after the network plugin was installed
kind|nodes not schedulable after cloud provider initialization|the nodes were not usable after the Hetzner integration started
kind|in-cluster API connectivity pre-flight check|pods could not reach the Kubernetes API
kind|wait for API server stability|the Kubernetes API was not stable
kind|wait for all nodes to be ready and schedulable|not all nodes became ready
kind|wait for kube-system DaemonSets to be ready|the system pods did not become ready
kind|failed to install infrastructure components|a cluster component could not be installed
broad|context deadline exceeded|a timeout that KSail did not explain further
broad|i/o timeout|a network timeout
broad|connection refused|a refused connection
ROWS
echo "$limit"
