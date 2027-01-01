# Gateway recovery eviction guard

This opt-in component is an offline proof. It targets creates on `pods/eviction`
in `kube-system` by the Gateway recovery service account. It reads the named Pod,
the ReplicaSet referenced by its controlling owner, and the `cilium-operator`
Deployment. Admission requires the caller's UID precondition to match the Pod's
UID and both controlling references to match their current owners by name and UID.

The policy only validates. An accepted request still goes through Kubernetes
eviction processing, including the native UID precondition and PodDisruptionBudget
checks. The reads establish evidence at admission time. The Pod UID precondition
also protects against replacement after admission.

Production leaves the component out. The existing Kyverno resource webhooks
exclude `kube-system`. Before rollout, verify webhook delivery scoped to the
recovery caller even during a webhook outage, the admission controller's read
access, and live Eviction and PodDisruptionBudget behavior. The native CLI tests
mock API responses, while the render check exercises the lookup templates and
confirms production omission.
