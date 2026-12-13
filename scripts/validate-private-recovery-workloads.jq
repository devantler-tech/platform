# Input is the signed native Kubernetes List. The runner has no authority
# to delegate API access, mount data, or create a network entry point.
def allowed($keys): type == "object" and (keys - $keys | length == 0);
def dns_label: type == "string" and test("\\A[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\\z");
def positive_integer: type == "number" and . > 0 and (. | floor) == .;
def approved_image:
  type == "string" and test("\\A[a-z0-9]+([.-][a-z0-9]+)*(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)+@sha256:[a-f0-9]{64}\\z")
  and (split("@sha256:") as $image |
    any($closure[0].artifacts[]; .kind == "image" and .name == $image[0] and .sha256 == $image[1]));
def container_port($port):
  if $port | type == "number" then any(.[]; .containerPort == $port)
  else ($port | dns_label) and any(.[]; .name == $port) end;
def probe($ports):
  allowed(["httpGet","initialDelaySeconds","periodSeconds","timeoutSeconds","successThreshold","failureThreshold"])
  and (.httpGet |
    allowed(["path","port","scheme"]) and
    (.path | type == "string" and startswith("/")) and
    ((.scheme // "HTTP") | IN("HTTP","HTTPS")) and
    (.port as $port | $ports | container_port($port)));
def resource_container:
  allowed(["name","image","imagePullPolicy","args","ports","securityContext","resources","readinessProbe","startupProbe","livenessProbe"])
  and (.name | dns_label)
  and (.image | approved_image)
  and .imagePullPolicy == "Never"
  and (.args // [] | type == "array" and all(.[]; type == "string"))
  and (.ports | type == "array" and length > 0 and all(.[];
    allowed(["name","containerPort","protocol"]) and
    (.name | dns_label) and (.containerPort | positive_integer and . <= 65535) and (.protocol // "TCP") == "TCP"))
  and (.ports as $ports | (.readinessProbe | probe($ports)) and
    (.livenessProbe == null or (.livenessProbe | probe($ports))) and
    (.startupProbe == null or (.startupProbe | probe($ports))))
  and (.securityContext |
    allowed(["allowPrivilegeEscalation","capabilities","readOnlyRootFilesystem","runAsNonRoot","runAsUser","runAsGroup"]) and
    .allowPrivilegeEscalation == false and .readOnlyRootFilesystem == true and
    .runAsNonRoot == true and (.runAsUser | positive_integer) and
    .capabilities == {drop:["ALL"]});
def private_deployment:
  .metadata.name as $name |
  allowed(["apiVersion","kind","metadata","spec"]) and
  .apiVersion == "apps/v1" and .kind == "Deployment" and
  (.metadata |
    allowed(["name","namespace","labels"]) and .namespace == $namespace and (.name | dns_label)) and
  (.spec |
    allowed(["replicas","selector","template","strategy","progressDeadlineSeconds","revisionHistoryLimit","minReadySeconds"]) and
    (.replicas | positive_integer) and
    .selector == {matchLabels:{"app.kubernetes.io/name":$name}} and
    (.template |
      allowed(["metadata","spec"]) and
      (.metadata | allowed(["labels"]) and .labels["app.kubernetes.io/name"] == $name) and
      (.spec |
        allowed(["automountServiceAccountToken","enableServiceLinks","containers","securityContext","terminationGracePeriodSeconds","nodeSelector"]) and
        .automountServiceAccountToken == false and .enableServiceLinks == false and
        .securityContext == {runAsNonRoot:true,seccompProfile:{type:"RuntimeDefault"}} and
        (.containers | type == "array" and length > 0 and all(.[]; resource_container)))));

length == 1 and (.[0] |
  allowed(["apiVersion","kind","items"]) and .apiVersion == "v1" and .kind == "List" and
  (.items | type == "array" and length > 0 and
    (map(.metadata.name) | length == (unique | length)) and all(.[]; private_deployment)))
