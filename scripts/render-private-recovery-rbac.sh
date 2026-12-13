#!/usr/bin/env bash
# Render the grants for one short-lived private recovery identity.
set -euo pipefail
export LC_ALL=C
[[ ( $# == 1 || ( $# == 3 && "$2" == rollback ) ) && "$1" =~ ^dr-[a-z0-9][a-z0-9-]{0,62}$ ]] || exit 2
subject="$1-activator"
deployments='[]'
if [[ $# == 3 ]]; then
  subject="$1-rollback"
  deployments=$(jq -ces '
    select(length==1) | .[0].items | select(type=="array" and length>0) |
    map(.metadata.name) | sort |
    select(length==(unique|length) and all(.[];
      type=="string" and test("\\A[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\\z")))
  ' "$3") || exit 2
fi

jq -n --arg name "$subject" --argjson deployments "$deployments" '
  def role($kind; $namespace; $rules):
    {apiVersion:"rbac.authorization.k8s.io/v1",kind:$kind,
     metadata:({name:$name} + $namespace),rules:$rules};
  def binding($kind; $namespace; $role):
    {apiVersion:"rbac.authorization.k8s.io/v1",kind:$kind,
     metadata:({name:$name} + $namespace),
     subjects:[{apiGroup:"rbac.authorization.k8s.io",kind:"User",name:$name}],
     roleRef:{apiGroup:"rbac.authorization.k8s.io",kind:$role,name:$name}};
  def identities:
    {apiGroups:[""],resources:["namespaces"],
     resourceNames:["kube-system","platform-recovery-workloads"],verbs:["get"]};
  def root_read:
    {apiGroups:["kustomize.toolkit.fluxcd.io"],resources:["kustomizations"],
     resourceNames:["flux-system"],verbs:["get"]};
  {namespace:"platform-recovery-workloads"} as $private |
  {namespace:"flux-system"} as $flux |
  {apiVersion:"v1",kind:"List",items:
   (if ($deployments|length)>0 then [
    role("ClusterRole"; {}; [identities]),
    binding("ClusterRoleBinding"; {}; "ClusterRole"),
    role("Role"; $flux; [root_read]),
    binding("RoleBinding"; $flux; "Role"),
    role("Role"; $private; [
      {apiGroups:["apps"],resources:["deployments"],verbs:["get","list"]},
      {apiGroups:[""],resources:["pods"],verbs:["list"]},
      {apiGroups:["apps"],resources:["deployments/scale"],resourceNames:$deployments,verbs:["get","update"]}
    ]),
    binding("RoleBinding"; $private; "Role")
   ] else [
    role("ClusterRole"; {}; [
      identities,
      {apiGroups:["admissionregistration.k8s.io"],
       resources:["validatingadmissionpolicies","validatingadmissionpolicybindings"],
       resourceNames:["platform-recovery-private-pod"],verbs:["get"]}
    ]),
    binding("ClusterRoleBinding"; {}; "ClusterRole"),
    role("Role"; $flux; [root_read]),
    binding("RoleBinding"; $flux; "Role"),
    role("Role"; $private; [
      {apiGroups:["apps"],resources:["deployments"],verbs:["create","get","list","watch"]},
      {apiGroups:[""],resources:["pods","services"],verbs:["list"]},
      {apiGroups:["networking.k8s.io"],resources:["networkpolicies"],verbs:["list"]}
    ]),
    binding("RoleBinding"; $private; "Role")
   ] end)}
'
