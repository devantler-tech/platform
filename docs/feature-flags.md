# Feature flags

**Feature flags — four independent layers (feature-flag-first, monorepo#2059).** Land new behaviour **off**, validate it, then flip it on — using the right layer, coarsest first:
1. **Runtime per-request flags → flagd + OpenFeature Operator**
   (`k8s/bases/infrastructure/controllers/openfeature-operator/`, `#2510`). Flag definitions live in Git
   as **`FeatureFlag` CRs** (`core.openfeature.dev/v1beta1`) reconciled by Flux; workloads opt in with
   the `openfeature.dev/enabled` + `openfeature.dev/featureflagsource` pod annotations. Prefer **flagd-proxy**
   sync (`provider: flagd-proxy` on the `FeatureFlagSource`) so pods need no cluster-wide API RBAC — and so
   Flux never fights the operator over the `flagd-kubernetes-sync` ClusterRoleBinding (that drift only happens
   under `provider: kubernetes`). A `FeatureFlag` CR belongs in the **`infrastructure` layer**, never the
   controllers layer (a CR can't share a Flux Kustomization with the controller that installs its CRD).
2. **Version rollout / traffic shifting → Flagger** (already deployed): the release/canary toggle — "is this build safe to shift traffic to?", metric-analysed auto-rollback. Distinct from per-user flags; not a runtime flag.
3. **Coarse component on/off → Helm `values` (`{{- if .Values.x.enabled }}`) + Kustomize overlays** — the low-tech gate; prefer values for simple on/off, reserve patches for what values can't express.
4. **Platform behaviour → Kubernetes `--feature-gates`** (alpha/beta/GA) — orthogonal, owned by Talos machine config.

**Pick the right tool, not always a flag:** a permanent setting is plain config; a version/traffic rollout is
Flagger (layer 2), not a runtime flag. **Flag lifecycle:** a *release* flag is short-lived and **removed after
rollout** (file the removal when it's born); only *kill-switch* and *permissioning* flags are long-lived.
FeatureFlag/FeatureFlagSource CRDs are runtime-installed, so add them to `validation.skipKinds`
in `ksail.yaml`+`ksail.prod.yaml` when the first CR lands (same as the Flagger/Tenant CRDs).

CI checks every authored `FeatureFlag.spec.flagSpec` with the pinned, offline
flagd schema via [`go run ./scripts/validate-feature-flags`](../scripts/validate-feature-flags/README.md). Run it before adding
or changing flags. The check reports empty coverage explicitly until a real flag
exists; skipping the runtime-installed CRD's manifest schema does not skip its
flag definitions. The operator requires a string default variant, which must
name a defined variant.
