# Validate the actual set of approvals before any is applied. Reject
# collisions in either order, including existing manual Gateway listeners.
def owner: .metadata.labels["platform.devantler.tech/hosted-project"];
def domain: if .kind == "Tenant" then .spec.hostedDomain.domain else .metadata.labels["platform.devantler.tech/hosted-domain"] end;
def one($kind; $ns; $name):
  map(select(.kind == $kind and .metadata.namespace == $ns and .metadata.name == $name)) |
  if length == 1 then .[0] else error("Expected one " + $ns + "/" + $kind + "/" + $name) end;

$gateway[0].spec.listeners | map(.hostname // empty) as $reserved |
$apps | map(select((.kind == "Tenant" or .kind == "Namespace") and domain != null)) as $approved |
[$approved[] | domain, ("www." + domain)] as $names |
($names | length == (unique | length)) and
all($names[]; . as $h | all($reserved[]; . != $h)) and
all($apps[]; (.kind != "Tenant" or .apiVersion != "platform.devantler.tech/v1") and
  (if .kind == "ListenerSet" or owner != null then
     . as $obj | any($approved[]; .metadata.name == ($obj | owner))
   else true end)) and
all($approved[];
  .metadata.name as $project | domain as $base |
  ($project | length <= 45 and (endswith("-dev") | not)) and
  (if .kind == "Namespace" then .metadata.labels["app.kubernetes.io/managed-by"] == "ksail"
   else .apiVersion == "kro.run/v1alpha1" and .metadata.namespace == "flux-system" and .spec.name == $project end) and
  ($base | length <= 63 and test("^([a-z0-9]([-a-z0-9]*[a-z0-9])?\\.)+[a-z]([-a-z0-9]*[a-z0-9])?$") and
   (test("^www\\.|(^|\\.)(devantler\\.tech|platform\\.lan)$") | not)) and
  ([$base, "www." + $base] as $hosts |
   ("hosted-" + $project) as $name |
   $apps | map(select(owner == $project)) |
   length == 9 and
   (one("ListenerSet"; $project; "hosted-domain") |
     domain == $base and .spec.parentRef == {name:"platform", namespace:"kube-system"} and
     (.spec.listeners | map(.hostname) == $hosts and
       all(.[]; .port == 443 and .protocol == "HTTPS" and
         .allowedRoutes == {namespaces:{from:"Same"},kinds:[{group:"gateway.networking.k8s.io",kind:"HTTPRoute"}]} and
         .tls == {mode:"Terminate",certificateRefs:[{name:$name,namespace:"kube-system",group:"",kind:"Secret"}]}))) and
   (one("HTTPRoute"; $project; "hosted-domain").spec |
     .parentRefs == [{group:"gateway.networking.k8s.io",kind:"ListenerSet",name:"hosted-domain"}] and
     .hostnames == $hosts and (.rules[0].backendRefs[0] | .namespace == null and (.port | type == "number"))) and
   (one("HTTPRoute"; "kube-system"; $name).spec |
     .parentRefs == [{name:"platform",sectionName:"http"}] and .hostnames == $hosts and
     .rules == [{matches:[{path:{type:"PathPrefix",value:"/"}}],
       filters:[{type:"RequestRedirect",requestRedirect:{scheme:"https",statusCode:301}}]}]) and
   (one("Certificate"; "kube-system"; $name).spec |
     .secretName == $name and .dnsNames == $hosts and .issuerRef == {kind:"Issuer",name:$name}) and
   (one("ReferenceGrant"; "kube-system"; $name).spec ==
     {from:[{group:"gateway.networking.k8s.io",kind:"ListenerSet",namespace:$project}],
      to:[{group:"",kind:"Secret",name:$name}]}) and
   (one("Issuer"; "kube-system"; $name).spec.acme.solvers[0].selector.dnsNames == $hosts) and
   (one("CiliumNetworkPolicy"; "cert-manager"; $name).spec.egress[0].toFQDNs | map(.matchName) == $hosts) and
   (one("CiliumNetworkPolicy"; "kube-system"; $name).spec.endpointSelector.matchLabels["platform.devantler.tech/hosted-project"] == $project) and
   (one("CronJob"; "kube-system"; $name).spec.jobTemplate.spec.template.spec.volumes[0].secret.secretName == $name)))
