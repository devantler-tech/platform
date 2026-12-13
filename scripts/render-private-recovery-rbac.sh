#!/usr/bin/env bash
# Render local review material for a separate, short-lived activation identity.
set -euo pipefail
export LC_ALL=C
[[ $# == 1 && "$1" =~ ^dr-[a-z0-9][a-z0-9-]{0,62}$ ]] || exit 2

jq -n --arg name "$1-activator" '
  def role($kind; $namespace; $rules):
    {apiVersion:"rbac.authorization.k8s.io/v1",kind:$kind,
     metadata:({name:$name} + $namespace),rules:$rules};
  def binding($kind; $namespace; $role):
    {apiVersion:"rbac.authorization.k8s.io/v1",kind:$kind,
     metadata:({name:$name} + $namespace),
     subjects:[{apiGroup:"rbac.authorization.k8s.io",kind:"User",name:$name}],
     roleRef:{apiGroup:"rbac.authorization.k8s.io",kind:$role,name:$name}};
  {namespace:"platform-recovery-workloads"} as $private |
  {namespace:"flux-system"} as $flux |
  {apiVersion:"v1",kind:"List",items:[
    role("ClusterRole"; {}; [
      {apiGroups:[""],resources:["namespaces"],
       resourceNames:["kube-system","platform-recovery-workloads"],verbs:["get"]},
      {apiGroups:["admissionregistration.k8s.io"],
       resources:["validatingadmissionpolicies","validatingadmissionpolicybindings"],
       resourceNames:["platform-recovery-private-pod"],verbs:["get"]}
    ]),
    binding("ClusterRoleBinding"; {}; "ClusterRole"),
    role("Role"; $flux; [
      {apiGroups:["kustomize.toolkit.fluxcd.io"],resources:["kustomizations"],
       resourceNames:["flux-system"],verbs:["get"]}
    ]),
    binding("RoleBinding"; $flux; "Role"),
    role("Role"; $private; [
      {apiGroups:["apps"],resources:["deployments"],verbs:["create","get","list","watch"]},
      {apiGroups:[""],resources:["pods","services"],verbs:["list"]},
      {apiGroups:["networking.k8s.io"],resources:["networkpolicies"],verbs:["list"]}
    ]),
    binding("RoleBinding"; $private; "Role")
  ]}
'
