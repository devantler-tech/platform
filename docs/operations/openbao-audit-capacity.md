# OpenBao audit capacity recovery

The file audit device appends records to persistent storage. If its filesystem
fills, OpenBao can refuse requests. Capacity work must preserve the audit records
and their storage bindings.

The [protected expansion on 21 November](https://github.com/devantler-tech/platform/actions/runs/44949191145)
completed the [approved capacity increase](https://github.com/devantler-tech/monorepo/issues/4976).
Two readbacks confirmed the requested and usable capacity, the original storage
bindings, and healthy unsealed service. The run and its immutable consumption
record preserve the evidence for that completed operation.

For future capacity work, use read-only inspection to compare each claim's
request, usable capacity, backing volume, and resize conditions. Confirm the
service remains healthy, preserve audit data, and review the current capacity
and cost before authorizing a new operation. Keep audit content and storage
identifiers private.

Track archival, restore readability, retention, and alerts in
[the audit storage lifecycle issue](https://github.com/devantler-tech/platform/issues/4671).
See [Kubernetes volume expansion](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#expanding-persistent-volumes-claims)
and the [OpenBao file audit device](https://openbao.org/docs/audit/file/).
