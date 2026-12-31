# Mattermost installation reconciler

Platform deployment resources own the Mattermost server, the database, TLS, local administration socket, and Kubernetes permissions. The namespaced `Installation` resource supplies the approved owner, employee and portal identities and the token revision. The portal uses the connection projection to own customer workspace membership.

The provider records verified Mattermost account IDs in its private staff Secret.
It deactivates removed staff accounts and reactivates a verified returning account
with its existing password and message history. The portal receives a separate
projection for its own account, announcements and the active-workspaces policy.
The provider preserves the customer memberships handled by the portal and removes
known staff who are outside the approved audience. Keep deployment-specific
workspace names and credentials in their managed configuration and Secret stores.

The controller checks for a current plan before each Mattermost write and again
before publishing connection data. A pause or replacement stops later writes
after the provider observes the change. A write already accepted by Mattermost
can finish. The provider has up to five seconds to record a verified account ID
privately after an interrupted pass. If it cannot confirm or record the account,
an operator needs to verify ownership before reconciliation can resume for that account.

The default unit tests simulate Mattermost and Kubernetes responses. The hosted
installation test uses a disposable Mattermost server and TLS-verified PostgreSQL
in a shared loopback-only network. Before rollout, prove that an ordinary staff
member cannot grant people outside the approved audience access to managed
channels, including after restart. Team Edition private channels ordinarily
allow members to change channel membership.
[Mattermost channel membership](https://github.com/mattermost/mattermost/blob/master/docs/main/end-user-guide/collaborate/channel-types.mdx)

Provider packaging, reviewed signature and provenance checks, and installation on Platform follow the source validation. Release the provider alone and verify its health and CRD establishment before applying an `Installation`.
