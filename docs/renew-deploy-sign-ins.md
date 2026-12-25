# Renew the deploy sign-ins

Deploys use an `os:admin` Talos certificate (`TALOS_CONFIG`) and the `admin@prod`
kubeconfig (`KUBE_CONFIG`), both in the GitHub environment `prod`. The
`check-deploy-sign-ins.yaml` workflow fails from 60 days before a certificate in
either one expires. The maintainer renews them, on the trusted operator device.

**Do it before the Talos certificate expires:** making a new one needs a valid
one. **Never upload `~/.talos/config` or `~/.kube/config`:** the first can only
read, so deploys would fail while the check says OK, and the second signs in with
OIDC and holds no certificate.

1. Retrieve the admin Talos configuration into a new private directory (`0700`),
   as under [Break-glass administration](talos-access.md#break-glass-administration).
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

5. Update both [recovery stores](talos-access.md#break-glass-administration), because
   their copies expire too. Then
   remove the private directory.

New client files do not help when the certificate **authority** is what ends
first. That needs a rotation of the cluster's certificate authority; see
[Cryptographic custody](./dr/crypto-custody.md#talos-cluster-pki).
