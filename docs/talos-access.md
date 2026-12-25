# Talos API access

Talos API access is certificate-based and role-scoped. Daily operator access
uses Talos's built-in `os:reader` role; `os:admin` is break-glass only.

`os:reader` exposes the safe inspection methods needed for routine diagnosis.
It can list filesystem paths, but cannot read file contents or invoke mutation
methods. Kubernetes access is a separate identity boundary; see
[kubectl OIDC login](./oidc-kubectl.md).

## Reader configuration

Generate the reader certificate from a valid admin configuration on the trusted
operator device. Target a control-plane node explicitly and give the reader a
bounded lifetime:

```bash
talosctl \
  --talosconfig /private/path/to/admin-talosconfig.yaml \
  --context prod \
  --nodes <control-plane-address> \
  config new /private/path/to/prod-reader.yaml \
  --roles=os:reader \
  --crt-ttl=8760h
```

Install the generated reader configuration as `~/.talos/config`; do not merge
it with a file that contains an admin context. The ambient configuration must
contain only `os:reader` contexts, and the active context must report
`Roles: os:reader` under `talosctl config info`.

## Break-glass administration

Keep the root Talos configuration in two trusted recovery stores:

- a locked iCloud Note available from the trusted operator device; and
- the approved OpenBao break-glass path, reachable through the administrator's
  Dex OIDC identity.

Do not merge the root context into `~/.talos/config`. For an exceptional node
operation, retrieve it into a short-lived mode-`0600` file, pass that path with
`--talosconfig`, perform the minimal operation, and remove the file. Confirm
afterward that `talosctl config info` again reports `os:reader`.

### Named OpenBao recovery fields

The existing recovery entry holds exactly two named string values: `kubeconfig`
and `talosconfig`. Each value is the complete configuration file, including its
original line breaks. Do not use serialized configuration documents as field
names or reconstruct them from an exported key.

Use the approved administrator identity and existing recovery entry; this
procedure grants no additional access. With shell tracing disabled, create a
fresh private directory (`0700`) and set `umask 077` before writing the export.
The public OpenBao route is browser-only: the proxy requires a browser session
before OpenBao authentication. A `bao` command against that route receives a
redirect; the daily Kubernetes identity cannot port-forward or exec into OpenBao.
Use the browser path below without depending on the kubeconfig being recovered:

1. On the trusted operator Mac, open the approved OpenBao URL, complete the
   outer browser sign-in, then authenticate in OpenBao with the administrator's
   existing Dex OIDC identity. Open the existing recovery entry; do not edit it.
2. Open the browser's Network developer tools, clear the request list, disable
   screenshots and preserve-log, then reload the secret's values page. Select
   its successful KV v2 read (`GET /v1/<mount>/data/<entry>`). The full JSON
   response contains `data.data`; a metadata or login response is not the export.
3. With clipboard history and cross-device clipboard sharing disabled, use
   **Copy response** on that one request. This copies only the response body
   ([Chrome reference](https://developer.chrome.com/docs/devtools/network/reference/)).
   Do not copy the request as cURL, request headers, or a HAR archive: these can
   retain authentication material. Save the clipboard directly to a new private
   file without printing it, then clear the clipboard:

   ```bash
   umask 077
   (set -C; pbpaste > /private/path/recovery-export.json)
   pbcopy < /dev/null
   ```

   If file creation fails, stop and repeat the read into a fresh private directory.

4. Stop and clear the network capture, close developer tools and sign out of
   OpenBao. If browser authentication or the service is unavailable, use the
   independent trusted recovery store above; do not change daily cluster access
   to make this export possible.

The [KV v2 response](https://openbao.org/docs/2.5.x/get-started/developer-qs/#step-5-retrieve-a-secret)
must retain the `data.data` envelope. The UI's field-only JSON is not that
envelope. Before using either file, follow
[named recovery field validation](../scripts/validate-break-glass/README.md) to
validate both fields and extract `--field talosconfig` or `--field kubeconfig`
to a new file in that private directory. Extraction preserves the exact bytes,
creates mode-`0600` files, and refuses an existing file or symlink.

Pass the extracted file and approved context explicitly to the relevant client.
Check Kubernetes API readiness and the intended recovery authorization, and use
a read-only Talos API call before an approved node operation. Shape validation
alone proves neither live access nor recovery coverage. Never print the export,
configuration values, or raw client configuration into logs. Remove the export,
extracted files and validator binary after use; daily access remains Kubernetes
OIDC and Talos `os:reader`.

If no admin Talos configuration remains, recovery is a cluster-PKI disaster
recovery event; follow [Cryptographic custody](./dr/crypto-custody.md).

## Renew the deploy sign-ins

Deploys use an `os:admin` Talos certificate (`TALOS_CONFIG`) and the `admin@prod`
kubeconfig (`KUBE_CONFIG`), both in the GitHub environment `prod`. The
`check-deploy-sign-ins.yaml` workflow fails from 60 days before a certificate in
either one expires. The maintainer renews them, on the trusted operator device.

**Do it before the Talos certificate expires:** making a new one needs a valid
one. **Never upload `~/.talos/config` or `~/.kube/config`:** the first can only
read, so deploys would fail while the check says OK, and the second signs in with
OIDC and holds no certificate.

1. Retrieve the admin Talos configuration into a new private directory (`0700`),
   as under [Break-glass administration](#break-glass-administration).
2. Make both new files, against one control-plane node. Leave out
   `--context`: a renewed file can name its context differently, and the current one
   is right in both cases:

   ```bash
   umask 077
   talosctl --talosconfig /private/path/admin.yaml \
     --nodes <control-plane-address> \
     config new /private/path/new-talosconfig.yaml --roles=os:admin --crt-ttl=8760h
   talosctl --talosconfig /private/path/admin.yaml \
     --nodes <control-plane-address> \
     kubeconfig /private/path/new-kubeconfig.yaml --merge=false
   ```

3. Test both. `config info` must show `os:admin` and the new end date, and the
   last command must reach the cluster through the context `admin@prod`:

   ```bash
   talosctl --talosconfig /private/path/new-talosconfig.yaml config info
   talosctl --talosconfig /private/path/new-talosconfig.yaml \
     --nodes <control-plane-address> version
   kubectl --kubeconfig /private/path/new-kubeconfig.yaml --context admin@prod get --raw /readyz
   ```

4. Store them, then start the check by hand. It must say OK for both:

   ```bash
   gh secret set TALOS_CONFIG --repo devantler-tech/platform --env prod \
     < /private/path/new-talosconfig.yaml
   gh secret set KUBE_CONFIG --repo devantler-tech/platform --env prod \
     < /private/path/new-kubeconfig.yaml
   gh workflow run check-deploy-sign-ins.yaml --repo devantler-tech/platform --ref main
   ```

5. Update both recovery stores above, because their copies expire too. Then
   remove the private directory.

New client files do not help when the certificate **authority** is what ends
first. That needs a rotation of the cluster's certificate authority; see
[Cryptographic custody](./dr/crypto-custody.md#talos-cluster-pki).
