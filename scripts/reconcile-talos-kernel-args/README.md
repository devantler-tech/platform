# Talos kernel-argument reconciliation

The offline Talos gate renders and patches both roles before validating either.
This helper then applies KSail's post-installer kernel-argument fold: when
normalized Image Factory extensions and either role's normalized arguments are
nonempty, remove `machine.install.extraKernelArgs` and set
`machine.install.grubUseUKICmdline: true` on both roles. Without extensions or
arguments, or with a nonblank explicit `spec.cluster.talos.schematicId`, both
files stay byte-for-byte unchanged. An explicit ID prevents KSail from passing
extensions to config generation; a whitespace-only ID does not. Auxiliary documents keep
their values and order; this does not migrate dedicated Talos install documents.

## Which KSail releases the mirror is valid for

The mirror is valid for a KSail release when the parts of the KSail source the
fold depends on are byte-identical to a set that was audited against it. Those
fold inputs are:

| Input | Why it matters |
| --- | --- |
| `pkg/fsutil/configmanager/` | Holds the fold itself (`talos/configs.go`) and its distribution caller (`ksail/distribution.go`). |
| `pkg/fsutil/generator/talos/` | Generates the Talos patches KSail injects into the configuration the fold then reads. |
| `pkg/apis/` | Defines the cluster configuration the caller reads the extensions and schematic ID from. |
| `charts/` | Carries the generated `Cluster` schema published from those types; earlier audits compared it, so it stays part of the set. |
| `go.mod`, `go.sum` | Pin the Talos machinery that encodes the machine configuration. |

`--check-pins` reads all explicit KSail pins in five files: CI, CD, the production
deployment action, direct-main validation and disaster recovery. They must be
explicit release versions and must all agree.
The disposable, non-Talos Cilium default-deny proof keeps its separately audited
KSail 7.193.8 / Cilium image pairing. The caller inventory accounts for that
independent profile without treating it as a deployment renderer.
The protected read-only storage pool preview has a separate explicit pin. It
uses the same source audit and leaves the five deployment pins in agreement.
The check fetches the relevant release tags from the public KSail repository, reads the
git object ID of each input, and passes only when all six equal one set
recorded in [`audited_inputs.go`](audited_inputs.go). A git tree ID covers every
file below it, so equal IDs mean equal content.

A KSail bump that leaves the inputs unchanged therefore passes with no edit
here, whatever the version is called. This includes releases between two
audited ones: 7.194.6 has the inputs audited at 7.194.7, so it now passes.

The check fails, and names what it could not accept, when:

- any input differs from every audited set (the message lists the changed
  inputs against the nearest set);
- the tag cannot be fetched, an input is absent, or an input is not the kind of
  object expected. A failed or partial read never passes;
- the pins are missing, malformed, not explicit versions, or disagree.

The tagged-source read also fails if its disposable checkout cannot be removed.
That failure clears all accepted source identities and preserves any earlier
source-read error. Regression controls keep the real Git reader and inject only
the removal failure, so this refusal is exercised under any process privileges.

The check runs in the unconditional changes job and needs network access to
`github.com`; each fetch has a
one-minute limit and a failed one is retried twice before the check fails. The fold command itself (three arguments) stays offline: it
checks that the pins agree and relies on `--check-pins` for the source audit.

### When the inputs change: what an audit must cover

A failing check is a request for a source audit, not for a new entry copied from
the error message. Before adding a set to `audited_inputs.go`:

1. Diff each changed input between the last audited release and the new one
   (`git diff v<old> v<new> -- <input>` in a KSail checkout).
2. In `pkg/fsutil/configmanager/talos/configs.go`, confirm `applySchematic`,
   `schematicKernelArgs` and `reconcileFoldedKernelArgs` still fold as
   described at the top of this file: same trigger (normalized extensions and
   arguments both nonempty), same result on both roles. If they do not, change
   `fold` in `main.go` and its tests in the same pull request.
3. In `pkg/fsutil/configmanager/ksail/distribution.go`, confirm an explicit
   nonblank schematic ID still keeps extensions away from config generation.
4. For a `pkg/fsutil/generator/talos/` change, confirm no generated patch sets
   `machine.install.extraKernelArgs` or `grubUseUKICmdline`, which would change
   when the fold triggers, and review what the changed patch does to this cluster.
5. For a `pkg/apis/` or `charts/` change, confirm the `spec.cluster.talos`
   fields this helper reads (`extensions`, `schematicId`) keep their names,
   types and defaults.
6. For a `go.mod` or `go.sum` change, confirm whether the Talos machinery
   version moved, and if so that it still encodes the install section the same
   way (run `scripts/tests/test-talos-render-kernel-args.sh`).
7. Record the new set with the release it was audited at, and add a paragraph
   to the history below saying what changed and why the mirror still holds.

Read the object IDs for the new set from the tag itself:

```bash
git fetch --depth=1 --filter=blob:none https://github.com/devantler-tech/ksail.git refs/tags/v<version>
git ls-tree FETCH_HEAD -- pkg/fsutil/configmanager pkg/fsutil/generator/talos pkg/apis charts go.mod go.sum
```

## Audit history

The first audited implementations are KSail **7.193.6**, commit
`a0622ef7d0f3072823832248a4f79612ed3a0e69`, **7.193.8**, commit
`00e671710f10bb251d54ecd71fac3d36634e66be`, **7.194.0**, commit
`bbe44951bfd0adcc570080c48007866460c709ca`, **7.194.3**, commit
`6c2d2f4b14594521e5001dec9a2796e7902ad610`, **7.194.4**, commit
`37dd45d12e4f445bf8874ee6e59671aa1eefd330`, and **7.194.5**, commit
`d03577f1e0e7465979c97348e5ebb34baf30f4fb`. Their Talos configuration and schematic
code, config manager and KSail distribution caller are byte-identical. The whole
`pkg/fsutil/configmanager/` tree is unchanged between 7.193.8 and 7.194.3. The
7.194.0 and 7.194.3 releases share tree
`d34f5f8c4f6467f6fc3f11f8bd791c904a5e50b6`, with every file unchanged.
The 7.194.4 release shares that same configuration-manager tree; its cluster API,
Go dependency inputs and distribution caller are also unchanged from 7.194.3.
Its autoscaler-node shaping repair is in the provisioner and does not alter this
post-installer fold. The 7.194.5 release retains the same configuration-manager,
cluster API and distribution caller trees/blobs. Its dependency versions and
checksums are unchanged; the only module edit marks the existing x/net dependency
as direct. Its dry-run transport repair does not change the mirrored fold.

**7.194.7**, commit `2af05101dd0328cbd9209ed1e435c4bbaebb41b8`, is audited as the
range 7.194.5 → 7.194.7 and is the first audited release whose configuration-manager
tree differs (`439ee0a33cf6ca597f5773bcb6db316900cb8149`). The only changed file in
that tree is `talos/configs.go`, where 7.194.6 makes `applySchematic` return the
computed schematic alongside its ID so KSail can register it with Image Factory before
an upgrade or snapshot uses it. `schematicKernelArgs`, `reconcileFoldedKernelArgs`,
`resolveInstallerVersion` and `applyInstallerImage` are byte-identical to 7.194.5, as
are the distribution caller, the cluster API tree, `go.mod` and `go.sum`; 7.194.7
itself changes only Hetzner bootstrap code. The intermediate 7.194.6 was never
deployed; it now passes because its inputs equal the set audited at 7.194.7.

**7.194.8**, commit `82a359d423a2c1f13a13560b6af0aed9031354c8`, is audited as the
range 7.194.7 → 7.194.8. The configuration-manager tree
(`439ee0a33cf6ca597f5773bcb6db316900cb8149`), the cluster API tree, `go.mod` and
`go.sum` are byte-identical to 7.194.7, so the mirrored fold is unchanged. The only
shipped source changes are in the Hetzner autoscaler provisioner, which now drops the
Longhorn default-disk label from autoscaled workers after the pool labels are applied;
the rest of the release is test and CI plumbing.

**7.194.9**, commit `40e3015e171eb037b31238c021d4b676f1f05858`, is audited as the
range 7.194.8 → 7.194.9. The configuration-manager tree
(`439ee0a33cf6ca597f5773bcb6db316900cb8149`), the cluster API tree, `go.mod` and
`go.sum` are byte-identical to 7.194.8, so the mirrored fold is unchanged. The
shipped source changes are outside the fold: the vcluster provisioner and the retry
helper it shares with KWOK drop an unused recovery path, the local-path-storage
installer takes an injectable transport, the generated chat documentation is
refreshed, and the Talos ingress-firewall generator adds the default pod CIDR
(`10.244.0.0/16`) to the kubelet rule of both the control-plane and the worker rule
sets. That last change does reach this cluster, because KSail injects those
rules at runtime when its own generated patch files are absent, as they are here. It
widens nothing in practice: `talos/*/allow-internal-nodepod-ingress.yaml` already
admits the pod CIDR to the kubelet port, and the rule count is unchanged. This is the
only audited release that changes `pkg/fsutil/generator/talos/`
(`8959ca398398f7bde09c312c362de7fb80936073` → `25c9c416e06b77937e68e71a213c1b2e9ed61205`).
No patch it generates sets `machine.install.extraKernelArgs` or
`grubUseUKICmdline`, so the fold triggers exactly as before.

**7.194.10**, commit `40c72e342ec90a5ea5cb50b69be34a5c2e897b90`, is audited as the
range 7.194.9 → 7.194.10. The configuration-manager tree
(`439ee0a33cf6ca597f5773bcb6db316900cb8149`), the cluster API tree, `go.mod` and
`go.sum` are byte-identical to 7.194.9, so the mirrored fold is unchanged. The
release ships no source change at all: its single commit touches only three of
KSail's own CI actions, which keep its system-test registry mirror cache complete
and within the cache budget.

**7.195.0**, commit `5d7556de76d1a6343f6e41ea8b9754deac09a99c`, is audited as the
range 7.194.10 → 7.195.0. The configuration-manager tree
(`439ee0a33cf6ca597f5773bcb6db316900cb8149`), the cluster API tree, the chart
tree, `go.mod` and `go.sum` are byte-identical to 7.194.10, so the mirrored fold
is unchanged. Its single commit changes `ksail workload validate`: the command
now evaluates the source's own Kyverno policies by default when the
configuration names Kyverno as the policy engine, as both `ksail.yaml` and
`ksail.prod.yaml` do. So that an explicit opt-out reaches the command, KSail's
generated assistant tool calls also forward a boolean flag set to false instead
of dropping it. That changes what this repository's CI and deploy validation
steps check, not what KSail writes to a cluster.

**7.195.1**, commit `74fab4c4d8b7a8348a0542988a83aeeb06bab5a6`, is audited as the
range 7.195.0 → 7.195.1. The configuration-manager tree
(`439ee0a33cf6ca597f5773bcb6db316900cb8149`), the cluster API tree, the chart
tree, `go.mod` and `go.sum` are byte-identical to 7.195.0, so the mirrored fold
is unchanged. Its two commits reword what the `Unmanaged` marker in
`ksail cluster list` means, and fix the kubeadm bootstrap on Hetzner: IPv4
forwarding is enabled before kubeadm runs, and the bring-up stops waiting once
cloud-init reports a failure. The Hetzner change lives in the bring-up base that
only the K3s and kubeadm Hetzner provisioners use; the Talos provisioner this
cluster runs on does not.

**7.197.1**, commit `75ff5337808c358631206aefb39c809cf788d33c`, is audited as the
range 7.195.1 → 7.197.1, which also covers 7.196.0 and 7.197.0. The
configuration-manager tree (`439ee0a33cf6ca597f5773bcb6db316900cb8149`), the Talos
generator tree, the cluster API tree and the chart tree are byte-identical to
7.195.1, so the mirrored fold is unchanged. 7.196.0 and 7.197.0 still carry
the 7.195.1 set in full; 7.197.1 is the first release audited since 7.194.5 that
changes `go.mod` and `go.sum`. Four modules moved and nothing else:
`golang.org/x/oauth2` 0.36.0 → 0.37.0, the Azure SDK `azcore` 1.23.0 → 1.23.1 and
`azidentity` 1.14.0 → 1.14.1, and the Microsoft authentication library 1.7.2 →
1.8.0. The Talos machinery version did not move. Of the four, the package that
holds the fold reaches only `golang.org/x/oauth2`, through the Kubernetes client
transport, and the two packages it reaches there (`oauth2` and `oauth2/internal`)
have byte-identical sources in both versions; that release changes only Google
default credential lookup and the Go version its own module declares. The shipped source changes are outside the fold: 7.196.0 adds an
experimental, opt-in option to `ksail workload validate` that also checks the
resources an operator generates from the manifests; it is off by default and no
validation step in this repository passes it, so what they check is unchanged;
7.197.0 makes `ksail project env reconcile` available without the experimental
flag; and 7.197.1, besides the four module updates, pins two telemetry modules in KSail's
separate desktop module. Three smaller changes in the range are inert here: the
default Argo CD chart moves from 10.9.2 to 10.9.4, which this Flux-managed cluster
never installs; the throwaway-cluster validation behind `--ephemeral` records what
it applied, which no step here uses; and a standalone tool that checks Hetzner node
user-data in KSail's own tests is added. See
[`applySchematic`, `schematicKernelArgs` and `reconcileFoldedKernelArgs`](https://github.com/devantler-tech/ksail/blob/6c2d2f4b14594521e5001dec9a2796e7902ad610/pkg/fsutil/configmanager/talos/configs.go#L1082)
and the [explicit schematic selection boundary](https://github.com/devantler-tech/ksail/blob/6c2d2f4b14594521e5001dec9a2796e7902ad610/pkg/fsutil/configmanager/ksail/distribution.go#L154).
KSail first computes the schematic and installs its image; this helper mirrors
the subsequent fold, using CI's already-generated install sections. It does not
register a schematic, replace installer images, contact a cluster or change
production configuration. Missing machine/install sections are not fabricated.

**7.202.3** is audited against 7.197.1 for the released same-version boot-image
recovery repair (#4668). The configuration manager adds a provider-specific
Kubernetes network patch, applied only for the nested Kubernetes provider;
the production Hetzner provider returns its existing configuration unchanged.
`applySchematic`, `schematicKernelArgs`, `reconcileFoldedKernelArgs` and the
explicit schematic-selection boundary are unchanged. The Talos generator tree
is byte-identical. The cluster API and chart edits add nested-network defaults
and clarify floating-IP and schema-location behavior; the extensions and
schematic-ID fields retain their names, types and defaults. The module inputs
include unrelated dependency updates, but the Talos machinery and YAML encoding
versions used by the fold do not move. The offline render regression verifies
both roles with the pinned Talos client. This adoption leaves the intended
production schematic and strict node-image readback unchanged.

**7.202.28**, commit `349f4a104cc9fe6d3b8db2e963b6203246ad8f4f`, is audited
against 7.202.3 for the released cluster-update ownership repair. Among the six
governed inputs, only the K3d Dockerfile image pin, the operator chart README,
`go.mod` and `go.sum` change. The complete Talos generator and cluster API trees
are byte-identical. Both the Talos configuration manager and the distribution
caller are byte-identical, preserving extension activation, the argument union
and reconciliation for both roles, and explicit schematic-ID precedence. The
Talos machinery, Image Factory, YAML and protobuf versions and checksums are
unchanged. Chart manifests, extension defaults and schematic-ID defaults are
unchanged. The offline render regression verifies both roles in production and
local configurations with the pinned Talos client. The ownership repair changes
how cluster updates cooperate with existing Helm owners; this adoption preserves
the intended production schematic and strict node-image readback.

**7.202.56**, commit `5e387655892643dcf322a03d2ceb6d9ca6030979`, is audited
against 7.202.28 for bounded Image Factory registration retries. The Talos
generator and cluster API trees are byte-identical. The configuration manager
reapplies a selected cluster name after inherited patches during regeneration;
its kernel-argument fold and distribution caller are unchanged. Extension
activation, the union and reconciliation of both roles' arguments, and explicit
schematic-ID precedence therefore remain unchanged. The chart changes normalize
its label and quote a README example; the extension and schematic-ID fields,
types and defaults are unchanged. Go and unrelated dependencies move, with
qualified source-authentication and Kubernetes compatibility replacements;
Talos machinery, Image Factory, YAML and protobuf versions and checksums are
unchanged. The offline render regression exercises both production and local
roles with the pinned Talos client. This adoption retains the intended production
schematic and strict node-image readback; retries share the original deadline
and do not accept permanent registration failures.

**7.202.59**, commit `f03d751da4a857622b3f8791b5482c2f372ddda4`, is audited
against 7.202.56 for the golangci-lint v2.14.0 pass. The Talos generator, chart,
`go.mod` and `go.sum` are byte-identical. Only two files change. The
configuration manager's `readConfig` now matches a missing config file with
`errors.AsType[viper.ConfigFileNotFoundError]` instead of `errors.As`, which
behaves the same. The cluster API change is limited to one test assertion that now
uses `reflect.TypeAssert`. The Talos fold in `talos/configs.go` and the
distribution caller are byte-identical, so extension activation, the argument
union and reconciliation for both roles, and explicit schematic-ID precedence are
unchanged. The extension and schematic-ID fields, types and defaults are
unchanged, and Talos machinery is unchanged.

**7.202.66**, commit `dee9de055be3b978331f208a39df6ff704127754`, is audited
against 7.202.59. The Talos generator, chart, configuration manager and cluster
API are byte-identical. Only `go.mod` and `go.sum` change, through five
dependency bumps outside the fold: Gateway API v1.6.3, smithy-go v1.28.3, the
OpenTelemetry log exporter v0.23.0 and log SDK v1.47.0, and `golang.org/x/sys`
v0.49.0. The Go directive and the Talos machinery module are unchanged, so the
mirrored fold still holds.

**7.202.68**, commit `1d929389b8a8ede417d9421996e50268d4610f1d`, is audited
against 7.202.66. The Talos generator, chart, configuration manager and cluster
API are byte-identical. Only `go.mod` and `go.sum` change, through two
dependency bumps outside the fold: the GitHub Copilot SDK v1.0.16 and
`hcloud-go` v2.52.0. The Go directive and the Talos machinery module are
unchanged, so the mirrored fold still holds.

**7.202.73**, commit `8dc1060d544f157f1fee623124e4607666bc81c6`, is audited
against 7.202.68. The Talos generator, chart, configuration manager and cluster
API are byte-identical. Only `go.mod` and `go.sum` change, through one
dependency bump outside the fold: the GitHub Copilot SDK v1.0.17. The Go
directive and the Talos machinery module are unchanged, so the mirrored fold
still holds.

**7.202.76**, commit `1f31818acd4d4f3a28731a037db24e102850eb62`, is audited
against 7.202.73. The Talos generator, chart, configuration manager and cluster
API are byte-identical. Only `go.mod` and `go.sum` change, through two
dependency bumps outside the fold: the AWS SDK STS service v1.51.2 and Wails
v3.0.0-beta.28. The Go directive and the Talos machinery module are unchanged,
so the mirrored fold still holds.

**7.202.80**, commit `f4c2ac75d39da783f57e91e824303d0957308071`, is audited
against 7.202.76. The Talos generator, chart, configuration manager and cluster
API are byte-identical. Only `go.mod` and `go.sum` change, through AWS SDK patch
bumps outside the fold: config v1.33.7, credentials v1.20.7, smithy-go v1.28.4
and the indirect signin, sso and ssooidc services. The Go directive and the
Talos machinery module are unchanged, so the mirrored fold still holds.

**7.203.0**, commit `d21c5bd92bcf694a82b36f84be573ef7fa13f8f1`, is audited
against 7.202.80. The configuration-manager change updates only the vCluster
image from 0.37.2 to 0.37.3; the Talos fold and distribution caller are
byte-identical. The Talos generator, cluster API and charts are unchanged,
preserving both-role argument folding and explicit schematic-ID precedence.
The module changes update Docker connections, the Flux Kustomize API, Azure
SDK modules, the AWS EKS service and vCluster modules. The Go directive,
Talos machinery, Image Factory and YAML/protobuf encoding dependencies and
checksums are unchanged. The offline render regression retains both production
and local roles, explicit and whitespace schematic IDs, and invalid-patch
refusals. This source audit changes no cluster configuration.

**7.203.3**, commit `12f5204d5e5341c5cb1a7d7f5647d4cf6b82884c`, is audited
against 7.203.0. The configuration manager, Talos generator, cluster API and
charts are byte-identical. Only `go.mod` and `go.sum` change, through
`golang.org/x/term` v0.46.0 → v0.47.0. The Go directive, Talos machinery and
YAML/protobuf encoding dependencies and checksums are unchanged, preserving
argument normalization, folding for both roles and explicit schematic-ID
precedence. The intervening documentation and EKS workflow changes do not
alter this platform's Talos path. The actual offline render regression retains
both production and local roles, explicit and whitespace schematic IDs, and
invalid-patch refusals. This source audit changes no cluster configuration.

**7.203.7**, commit `882273c06199efe2635280233734bce7c0fb5fee`, is audited
against 7.203.3. The configuration manager, Talos generator, cluster API and
charts are byte-identical. Only the module inputs change: AWS SDK core
v1.47.1 → v1.47.2, STS v1.51.2 → v1.51.3 and their indirect AWS modules,
plus the GitHub Copilot SDK v1.0.17 → v1.0.19. The Go directive, Talos
machinery, Image Factory and YAML/protobuf dependencies and checksums are
unchanged, preserving argument normalization, both-role folding and explicit
schematic-ID precedence. The other two releases update only KSail's own
retired-repository-link and disk-cleanup CI actions. Neither those actions nor
the changed AWS and Copilot paths are used by this platform's Talos rendering.
The existing offline render regression covers both production and local roles,
explicit and whitespace schematic IDs, and invalid-patch refusals.

**7.203.11**, commit `8dec8dd8362cc46922f73252d04d918a635b9f51`, is audited
against 7.203.7. The configuration manager, Talos generator, cluster API and
charts are byte-identical. Only the module inputs change: AWS SDK config
v1.33.7 → v1.33.8, credentials v1.20.7 → v1.20.8 and their indirect IMDS,
sign-in, SSO and SSO-OIDC modules, plus `github.com/cli/go-gh/v2` v2.16.1 →
v2.16.2. The Go directive, Talos machinery, Image Factory and YAML/protobuf
dependencies and checksums are unchanged, preserving argument normalization,
both-role folding and explicit schematic-ID precedence. The other source changes
touch KSail's EKS inventory summary and its own CI workflow pins, neither of
which is used by this platform's Talos rendering. The existing offline render
regression covers both production and local roles, explicit and whitespace
schematic IDs, and invalid-patch refusals.

**7.203.13**, commit `9ca69e7515bc9d6b08a9e3de630f5a609efb659b`, has fold inputs
byte-identical to 7.203.11, so it passes against that set. Its changes make
`cluster update` upgrade Argo CD when its chart values drift and rework the
vCluster provisioner. This platform installs Flux, whose chart is not probed,
and runs no vCluster; none of the changes touches the Talos configuration
manager, generator, cluster API, charts or modules.

**7.203.14**, commit `ee5fe3922267eb83f074c2fcccdfdc5c8586d3c7`, is audited
against 7.203.13. Its only change bumps the vCluster Kubernetes image in
`pkg/fsutil/configmanager/vcluster/Dockerfile` from v1.36.5 to v1.37.1, which
feeds only the vCluster default Kubernetes version. This platform runs Talos,
not vCluster, and the Talos generator, cluster API, charts and modules are
byte-identical, so argument normalization, both-role folding and explicit
schematic-ID precedence are preserved.

**7.203.16**, commit `4c1c4df5d19d11a601123a85fc4b2955d8d43c3c`, is audited
against 7.203.14. The configuration manager, Talos generator, cluster API and
charts are byte-identical. Only the module inputs change: AWS SDK v1.47.2 →
v1.47.3, credentials v1.20.8 → v1.20.9, STS v1.51.3 → v1.51.4, smithy-go
v1.28.4 → v1.28.5 and their indirect IMDS, internal, sign-in, SSO and SSO-OIDC
modules; every changed checksum belongs to those AWS modules. The Go directive,
Talos machinery, Image Factory and YAML/protobuf dependencies are unchanged,
preserving argument normalization, both-role folding and explicit schematic-ID
precedence. The other changes touch KSail's documentation redirects, its VS Code
extension and its own dependency automation, none of which this platform's Talos
rendering uses.

**7.203.17**, commit `93bc08b593353cebecdaf1090389c0e4fdebf40a`, is audited
against 7.203.16. Its only change is one dependency update: `golang.org/x/mod`
v0.41.0 → v0.42.0, with indirect `golang.org/x/tools` v0.50.0 → v0.51.0 and
`golang.org/x/telemetry`; every changed checksum belongs to those three modules.
The configuration manager, Talos generator, cluster API and charts are
byte-identical, and `golang.org/x/mod` is imported only by KSail's internal
release and maintenance tooling, so argument normalization, both-role folding
and explicit schematic-ID precedence are preserved.

**7.203.18**, commit `045d1cd94d1313298f3d15144552cec8061882ed`, has fold inputs
byte-identical to 7.203.17, so it passes against that set. Its only change
updates an action pin in KSail's own CI workflow, which this platform's Talos
rendering does not use.

**7.203.19**, commit `387d639d50c3ce4211cb8ee3e59cd2212291471a`, is audited
against 7.203.18. Its only change is one dependency update: `golang.org/x/crypto`
v0.57.0 → v0.58.0 with `golang.org/x/text` v0.42.0 → v0.43.0; every changed
checksum belongs to those two modules. The configuration manager, Talos
generator, cluster API and charts are byte-identical, and KSail's own code
imports `golang.org/x/crypto` only for SSH bootstrap and Hetzner provisioning
and `golang.org/x/text` only in the CLI chat interface, so argument
normalization, both-role folding and explicit schematic-ID precedence are
preserved.

**7.203.20**, commit `c83dfa39b5347fdcd81f1f64ef3dbb610a550d91`, is audited
against 7.203.19. Its only change is one dependency update:
`github.com/aws/aws-sdk-go-v2/service/cloudformation` v1.81.1 → v1.82.1; every
changed checksum belongs to that module. The configuration manager, Talos
generator, cluster API and charts are byte-identical, and KSail imports the
CloudFormation client only in its EKS client, which the Talos fold never uses.

**7.203.21**, commit `97e0f2c587da4ed1096da3a495eba1c94bc133a5`, is audited
against 7.203.20. Its only change is one dependency update:
`github.com/aws/aws-sdk-go-v2/config` v1.33.8 → v1.33.9; every changed
checksum belongs to that module. The configuration manager, Talos generator,
cluster API and charts are byte-identical, and KSail imports the AWS
configuration loader only in its AWS credential, SSO and EKS code, which the
Talos fold never uses.

**7.203.34**, commit `70a9d1314b4ddb38b8f590bd3428509f260fe713`, is audited
against 7.203.21. The configuration manager, Talos generator, cluster API and
charts are byte-identical. Only `go.mod` and `go.sum` change: Kubescape
`opa-utils` v0.0.314 → v0.0.315 and AWS SDK EKS v1.103.0 → v1.104.1. Every
changed checksum belongs to those two modules; the Go directive, Talos
machinery and encoding dependencies are unchanged. The complete 1,016-package
dependency closure of the Talos configuration manager, generator and cluster
API contains neither changed module. Source review confirms the normalized
extension/argument trigger, both-role fold and explicit schematic-ID precedence
are unchanged. The other release changes affect image export, local web UI
request validation, Hetzner shutdown reporting, Gatekeeper drain behavior and
KSail's own documentation, CI and scanner exception; none changes the mirrored
fold. The offline render regression retains both production and local roles,
explicit and whitespace schematic IDs, and invalid-patch refusals. This audit
changes no cluster configuration or vulnerability exception.

**7.204.30**, commit `0df3e213ad5d42308f9f60858f874637c6a798c5`, is audited
against 7.203.34. The Talos generator and `configmanager/talos`, which holds the
fold, are byte-identical. In the distribution caller, only the default Kind
configuration literal changes spelling (Go 1.27 promoted-field form) and the
explicit schematic-ID path is untouched. The cluster API and charts add one
optional `spec.workload.validation.kyvernoApiCallResponses` path and spell
`NewCluster`'s type metadata the same way; `spec.cluster.talos` keeps its names,
types and defaults. `go.mod` moves the Go directive from 1.26.9 to 1.27.3 and
seven modules: azidentity, the Microsoft authentication library, Cilium, the
Copilot SDK, go-jose, Sigstore and Wails. Talos machinery stays at
v1.14.0-alpha.2 and the YAML encoders are unchanged. None of the seven is in the
dependency closure of the Talos configuration manager, generator or cluster API;
three reach the wider distribution manager only through AKS and OCI encryption
code the Talos path never calls. This audit changes no cluster configuration or
vulnerability exception.

**7.205.1**, commit `51af0033df04e3c3f8f18f58802204f4e5d136ef`, is audited
against 7.204.30. The configuration manager, Talos generator, cluster API and
charts are byte-identical. `go.mod` and `go.sum` change one module, the indirect
`go-chi/chi` from v5.3.0 to v5.4.0. Talos machinery stays at v1.14.0-alpha.2 and
the YAML encoders are unchanged. At this tag `go list -deps` finds the module in
neither the Talos configuration manager, generator and cluster API, nor the wider
distribution manager; the same read finds the machinery packages. This audit
changes no cluster configuration or vulnerability exception.

**7.205.3**, commit `720eb6f50e57a5cd1d3849c500ec1081b6e95214`, is audited
against 7.205.1; 7.205.2 has the inputs audited at 7.205.1. The configuration
manager, Talos generator, cluster API and charts are byte-identical. `go.mod` and
`go.sum` change one module: `loft-sh/log` drops the `devantler/log` fork and moves
to the upstream commit holding the same fix. Talos machinery stays at
v1.14.0-alpha.2 and the YAML encoders are unchanged. At this tag `go list -deps`
finds the module in neither the Talos configuration manager, generator nor cluster
API. It reaches the wider distribution manager only through KSail's vCluster
provisioner and the vCluster packages it imports, which the Talos path never calls.
This audit changes no cluster configuration or vulnerability exception.

**7.206.5**, commit `39c185897f2d581578a90498b2dcc2871c4399a6`, is audited
against 7.205.3; 7.206.0 has the inputs audited at 7.205.3. The configuration
manager, Talos generator and charts are byte-identical. `pkg/apis` adds an
unexported `pendingLiveValidation` field and an `AwaitsLiveValidationOn` reader for
the generated support matrix; validation, `spec.cluster.talos`, names, types and
defaults are unchanged. `go.mod` and `go.sum` change one module, `wailsapp/wails/v3`
from v3.0.0-beta.30 to v3.0.0-beta.31. Talos machinery stays at v1.14.0-alpha.2 and
the YAML encoders are unchanged. At this tag `go list -deps` finds the module in
neither the Talos configuration manager, generator nor cluster API; the same read
finds the machinery packages. This audit changes no cluster configuration or
vulnerability exception.

**7.206.23**, commit `00da4dba076374a13a6f3c6e299f5be01ee9db83`, is audited
against 7.206.5. The configuration manager, Talos generator, cluster API and
charts are byte-identical. `go.mod` and `go.sum` change one module,
`wailsapp/wails/v3` from v3.0.0-beta.31 to v3.0.0-beta.33. Talos machinery stays
at v1.14.0-alpha.2 and the YAML encoders are unchanged. At this tag `go list -deps`
finds the module in neither the Talos configuration manager, generator nor
cluster API; the same read finds the machinery packages. This audit changes no
cluster configuration or vulnerability exception.

**7.206.24**, commit `f01480bd8e5463b69660c380d9167d7357ec32bf`, is audited
against 7.206.23. The Talos generator, cluster API, charts, `go.mod` and `go.sum`
are byte-identical. In the configuration-manager tree the only changed file is the
generated `mocks.go` test double: `NewMockConfigManager` now marks itself and its
cleanup as test helpers, and `Load` takes `any` instead of `interface{}`.
`talos/configs.go` and `ksail/distribution.go` are byte-identical to 7.206.23, so
`applySchematic`, `schematicKernelArgs`, `reconcileFoldedKernelArgs` and the
schematic-ID guard are unchanged. This audit changes no cluster configuration or
vulnerability exception.

**7.206.33**, commit `69090121cd15884513f81afc68c7cc2d5dcc30fe`, is audited
against 7.206.24. The configuration manager, Talos generator, cluster API and
charts are byte-identical, so `applySchematic`, `schematicKernelArgs`,
`reconcileFoldedKernelArgs` and the schematic-ID guard are unchanged. `go.mod`
and `go.sum` move only the EKS SDK, `go-gh`, `go-colorful`, Wails, `goldmark`
and the locally replaced `charmbracelet/x/ansi`; no `siderolabs` module moves,
so the Talos machinery and its YAML encoders are unchanged. This audit changes
no cluster configuration or vulnerability exception.

**7.206.51**, commit `a84341a9950ab90c8661eaf0d06771cbfee92df5`, is audited
against 7.206.33. The Talos generator, cluster API and charts are byte-identical.
In the configuration-manager tree the only changed file is
`vcluster/Dockerfile`, which moves the vCluster provider's image pins
(`vcluster-pro` 0.37.4 to 0.37.5, `kubernetes` v1.37.1 to v1.37.2); `talos/`
and `ksail/` are byte-identical, so `applySchematic`, `schematicKernelArgs`,
`reconcileFoldedKernelArgs` and the schematic-ID guard are unchanged. `go.mod`
and `go.sum` move only `copilot-sdk/go`, `kyverno/kyverno`, `kyverno/sdk` and
`loft-sh/vcluster`, and drop the indirect `IGLOU-EU/go-wildcard`; no `siderolabs`
module moves, so the Talos machinery and its YAML encoders are unchanged. This
audit changes no cluster configuration or vulnerability exception.

**7.206.57**, commit `b2f151ac5688e063d63ce721f4937a0a1742f3f1`, is audited
against 7.206.51; 7.206.56 has the same inputs. The Talos generator, cluster API
and charts are byte-identical. In the configuration-manager tree the only changed
file is `vcluster/Dockerfile`, which moves the vCluster provider's `kubernetes`
v1.37.2 image to a new digest; `talos/` and `ksail/` are byte-identical, so
`applySchematic`, `schematicKernelArgs`, `reconcileFoldedKernelArgs` and the
schematic-ID guard are unchanged. `go.mod` and `go.sum` move only cloud SDK,
`copilot-sdk/go`, `hcloud-go`, Prometheus, `klauspost/compress`, `x/net`,
`x/time` and Google API modules; no `siderolabs` or YAML module moves, so the
Talos machinery and its YAML encoders are unchanged. This audit changes no
cluster configuration or vulnerability exception.

**7.206.69**, commit `1c0ef8798d6623b39c61352f3122aa587de3987f`, is audited
against 7.206.57; 7.206.68 has the same inputs, and 7.206.58 through 7.206.67
have the inputs audited at 7.206.57. The configuration manager, Talos generator,
cluster API, charts and `go.sum` are byte-identical, so `applySchematic`,
`schematicKernelArgs`, `reconcileFoldedKernelArgs` and the schematic-ID guard are
unchanged. The only `go.mod` change (KSail #8126) moves the existing
`klauspost/compress` v1.20.1 requirement from the indirect block to the direct
one; no module version changes, so the Talos machinery and its YAML encoders are
unchanged. This audit changes no cluster configuration or vulnerability exception.

**7.206.75**, commit `7d2b40a1919e2172916157ba03b3ef69b0b40540`, is audited
against 7.206.69. The Talos generator, cluster API and charts are byte-identical.
In the configuration-manager tree the only changed file is `vcluster/Dockerfile`,
which moves the vCluster Pro image from 0.37.5 to 0.37.6; `talos/` and `ksail/`
are byte-identical, so `applySchematic`, `schematicKernelArgs`,
`reconcileFoldedKernelArgs` and the schematic-ID guard are unchanged. `go.mod`
and `go.sum` move only `cel-go`, AWS SDK, Flux `pkg/apis/meta`, `gomega` and
Wails modules, and the `k8s.io/apimachinery` requirement whose replacement stays
at v0.36.5; no `siderolabs` or YAML module moves, so the Talos machinery and its
YAML encoders are unchanged. This audit changes no cluster configuration or
vulnerability exception.

**7.206.77**, commit `44531613b995adec14a635ce17db5814f8e1428d`, is audited
against 7.206.75. The configuration-manager tree, Talos generator, cluster API
and charts are byte-identical, so `applySchematic`, `schematicKernelArgs`,
`reconcileFoldedKernelArgs` and the schematic-ID guard are unchanged. `go.mod`
and `go.sum` add `go-licenses/v2` with its `licenseclassifier/v2` and
`httpreplay` dependencies, and move only the indirect `loft-sh/external-types`
and `openreports/reports-api` modules; no `siderolabs` or YAML module moves, so
the Talos machinery and its YAML encoders are unchanged. This audit changes no
cluster configuration or vulnerability exception.

**7.206.81**, commit `57b705c5379faf718d7ac8971f89154df8597474`, is audited
against 7.206.77. The configuration manager, Talos generator, cluster API and
charts are byte-identical, so the normalized extension/argument trigger,
both-role fold and explicit schematic-ID boundary are unchanged. `go.mod` and
`go.sum` move only the Google Container client, AWS EKS client, AWS Smithy,
Copilot SDK and `klauspost/compress` modules. The first four are absent from
the Talos configuration manager, generator and cluster API dependency closure;
`compress` remains reachable through its Zstandard packages. Talos machinery
stays at v1.14.0-alpha.2 and the YAML encoders are unchanged. The real offline
render regression checks both roles, schematic-ID precedence and invalid-patch
refusal. Other release changes update Argo CD, release-tag retention and KSail's
own CI; none changes the mirrored fold. This audit changes no cluster
configuration or vulnerability exception.

**7.208.0**, commit `42888c3563d15113f842ef2c849eeb443d68d5ed`, is audited
against 7.207.1, whose inputs equal the 7.206.81 set. The configuration manager,
Talos generator, cluster API, charts and `go.sum` are byte-identical, so the
normalized extension/argument trigger, both-role fold and explicit schematic-ID
boundary are unchanged. The only `go.mod` change (KSail #8189) moves the
existing `fluxcd/pkg/apis/kustomize` v1.19.2 requirement from the indirect block
to the direct one; no module version changes, so the Talos machinery and its
YAML encoders are unchanged. The release's other change generates Flux CEL
health checks for HelmReleases in KSail's workload generator, which the
mirrored fold does not use. This audit changes no cluster configuration or
vulnerability exception.

**7.211.0**, commit `ad13d562d14268e1e0dc7b986f88e25153f01ca4`, is audited
against 7.208.0. The configuration manager, Talos generator, `go.mod` and
`go.sum` are byte-identical, so the normalized extension/argument trigger,
both-role fold, explicit schematic-ID boundary and Talos machinery are
unchanged. The cluster API and chart changes add two observed-state status
fields, `status.observedDistribution` and `status.observedProvider`, with their
CRD print columns and a chart upgrade note, and keep the status out of
spec-default pruning so the operator's status round-trips. `options.go`, which
defines `spec.cluster.talos.extensions` and `schematicId`, is unchanged, so both
fields keep their names, types and defaults. This audit changes no cluster
configuration or vulnerability exception.

**7.212.0**, commit `308077e2888966260c55e0fdd086347cfcb4ccc3`, is audited
against 7.211.0. The configuration manager, Talos generator and cluster API
are byte-identical, preserving the normalized extension/argument trigger,
both-role fold and explicit schematic-ID boundary. The chart adds only
`list nodes` to the operator role for the nested Kind network collision guard;
the Talos schema is unchanged. The module changes update AWS, gRPC and
Kubernetes dependencies and their transitive requirements; Talos machinery and
its YAML encoders retain their versions. The real offline render controls
exercise both roles, explicit schematic IDs and invalid patches.

**7.212.5**, commit `7f6ff621579de15956dc5c6a128fd0bce4b79091`, is audited
against 7.212.0. The configuration manager, Talos generator, cluster API and
chart are byte-identical, so the fold's trigger, both-role output and explicit
schematic-ID boundary are unchanged. The only module change moves the AWS EKS
SDK from v1.105.0 to v1.105.1 and its two checksum lines; Talos machinery and
its YAML encoders keep their versions. This audit changes no cluster
configuration or vulnerability exception.

**7.212.6**, commit `23e4258f9c2cb13b5b376a3e21b31cb422e2436c`, is audited
against 7.212.5. Only `go.mod` and `go.sum` change; the configuration manager,
Talos generator, cluster API and chart are byte-identical, so the fold's
trigger, both-role output and explicit schematic-ID boundary are unchanged. The
module change moves the COSI runtime from v1.16.3 to v1.16.4 and refreshes
indirect OpenAPI, OpenTelemetry, gRPC gateway, genproto and `golang.org/x`
modules. Talos machinery and its YAML encoders keep their versions. This audit
changes no cluster configuration or vulnerability exception.

**7.212.7**, commit `c9d252980ef7e6c52536851fea600b3616aaf3e4`, is audited
against 7.212.6. Only `go.mod` and `go.sum` change; the configuration manager,
Talos generator, cluster API and chart are byte-identical, so the fold's
trigger, both-role output and explicit schematic-ID boundary are unchanged. The
only module change moves the snapshot-test library `go-snaps` from v0.5.23 to
v0.5.25 and its two checksum lines. Talos machinery and its YAML encoders keep
their versions. This audit changes no cluster configuration or vulnerability
exception.

**7.212.9**, commit `41a8ea06da57a4b53744cad7a617d6294e7ad588`, is audited
against 7.212.7. Only `go.mod` and `go.sum` change; the configuration manager,
Talos generator, cluster API and chart are byte-identical, so the fold's
trigger, both-role output and explicit schematic-ID boundary are unchanged. The
only module change moves the indirect compression library `andybalholm/brotli`
from v1.2.0 to v1.2.7 and its two checksum lines. Talos machinery and its YAML
encoders keep their versions. This audit changes no cluster configuration or
vulnerability exception.

**7.212.12**, commit `8eb3950586369daa1639b682f2396977f8bec963`, is audited
against 7.212.9. Only `go.mod` and `go.sum` change; the configuration manager,
Talos generator, cluster API and chart are byte-identical, so the fold's
trigger, both-role output and explicit schematic-ID boundary are unchanged. The
only module change moves `github.com/cilium/cilium` from v1.20.3 to v1.20.4 and
its two checksum lines. Talos machinery and its YAML encoders keep their
versions. This audit changes no cluster configuration or vulnerability exception.

**7.213.0**, commit `8694dec9a313c4520af8b0f7ccd68ff74cdc9d2c`, is audited
against 7.212.20. The configuration manager and Talos generator are
byte-identical. The API and chart add the per-pool patch field and preserve
the extension and schematic ID fields. The release promotes its existing
containerd libraries to direct dependencies and updates vCluster while
keeping the Talos machinery and YAML encoder versions. The Hetzner lifecycle
applies pool patches after the shared worker template and before preserving
node-managed configuration. The platform uses that path to retain prepared
disk profiles during ordinary updates and when provisioning pool members.

**7.216.21**, commit `78677a11b150ec5efd5dd57124b4b201cb02a611`, is audited
for the read-only storage pool preview. The cluster API and chart add the
per-pool patch input while keeping the extension and schematic ID fields. The
Talos generator remains byte-identical and the explicit schematic ID still
prevents the extension fold. The updated Talos machinery preserves the
installer fields and folded kernel arguments on both roles in the release's
native tests. The platform's pinned Talos client independently validates the
normal and staged layouts.

**7.216.43**, commit `de5221fa90d6ba41905e12e1421f0ac0d2f5edd1`, keeps the Talos
generator byte for byte. The configuration manager updates the default Talos
and vCluster Kubernetes versions. Production pins its versions in
`ksail.prod.yaml`. The API and chart add `requireStorageHealth`; it defaults to
false and is consulted by the Talos upgrade path. The installer schematic and
kernel-argument fields stay compatible. The dependency updates cover CEL,
Cilium, Flux and the Kubernetes utility module. The Talos machinery and YAML
encoder versions stay the same.

**7.216.59**, commit `b37554aaddaef8a952c21d8d2df2b817c1268ee3`, keeps the Talos
generator, the API and the chart byte for byte. The configuration manager adds
the Hetzner private network to the address selection of every node (`kubelet`
`nodeIP.validSubnets`) and of every control plane's etcd (`advertisedSubnets`),
unless a patch already selects addresses; no patch here does. It adds no
extension, installer or kernel-argument field, so the fold's input and output are
unchanged. The dependency updates cover the AWS SDK, vCluster, Flux, the Copilot
SDK and Kubernetes patch releases. The Talos machinery and YAML encoder versions
stay the same.

```bash
go run ./scripts/reconcile-talos-kernel-args --check-pins
go run ./scripts/reconcile-talos-kernel-args ksail.prod.yaml controlplane.yaml worker.yaml
go test ./scripts/reconcile-talos-kernel-args
bash scripts/tests/test-talos-render-kernel-args.sh
```

The real offline test executes the actual CI render step with the pinned
`talosctl`: both production roles must lose their arguments and use the UKI
command line, while both local roles retain their explicit no-extension values.
An invalid machine-type patch must fail for each role in each environment.
The same actual caller preserves both roles' arguments and UKI values with an
explicit schematic ID, while a whitespace-only ID still permits folding.
`TALOSCTL_BIN` may point at a locally verified client of the pinned version.
No local cluster is started.

**7.202.3**, commit `f9172ab810fdcb94b47351d04d70708f6878e10a`, is audited as
the range 7.197.1 → 7.202.3. The Talos generator is byte-identical. The changed
configuration manager adds pod/service network patches for the nested Kubernetes
provider; that path is a no-op for this platform's Hetzner provider. The fold's
trigger, argument normalization, both-role output, installer-image selection and
explicit schematic-ID boundary are unchanged. The API and chart changes add
network defaults and clarify existing settings; the extensions and schematic-ID
fields retain their names, types and defaults. Dependency updates do not change
Talos machinery or its YAML encoder. The offline render test still exercises both
roles and rejects invalid patches.

This release also contains [KSail #7300](https://github.com/devantler-tech/ksail/pull/7300):
same-version boot-image changes now trigger a node rollout instead of being
silently skipped. Its [final-head provider trial](https://github.com/devantler-tech/ksail/actions/runs/37591901167)
verified a same-version image update, readiness, a second no-change plan and
cleanup on a temporary single-node cluster. That trial does not cover autoscaled
nodes or an interrupted rollout; the release's regression tests cover those paths.
