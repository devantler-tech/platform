# Tetragon

Tetragon is Cilium's eBPF-based security observability and runtime enforcement agent. It observes process execution, syscalls, file access, and network activity at the kernel level and exports the events for auditing and alerting.

On this platform the agent writes its built-in process lifecycle events to a file on the node, where Coroot's node agent
ingests them. Coroot also collects the agent's metrics. `tetragon_events_total` counts the events by type, namespace,
workload and program (`binary`). It counts Longhorn's own routine checks too, although `exportDenyList` keeps those out of
the log store. On those series `pod` is the Tetragon agent, not the pod that ran the process.

Enforcement is opt-in per workload. The one policy,
[`enforce-protect-system-files`](../../tracing-policies/enforce-protect-system-files.yaml), kills a process that
writes to system or binary directories, but only in pods labelled
`tetragon.devantler.tech/enforce-file-integrity: "true"`. No workload manifest in this repository carries that
label, so these manifests switch enforcement on for nothing. Runtime detection is Kubescape's job; see [runtime
security](../../../../../docs/runtime-security.md).

- [Documentation](https://tetragon.io/docs/)
- [Helm Chart](https://github.com/cilium/tetragon/tree/main/install/kubernetes/tetragon)
