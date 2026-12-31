# Mattermost installation reconciler

Platform deployment resources own the Mattermost server, the database, TLS, local administration socket, and Kubernetes permissions. The namespaced `Installation` resource supplies the approved owner, employee and portal identities and the token revision. The portal uses the connection projection to own customer workspace membership.

The provider records verified Mattermost account IDs in its private staff Secret. It removes staff access using those IDs and keeps the message history. The portal receives a separate projection for its own account, announcements and the active-workspaces policy. Keep deployment-specific workspace names and credentials in their managed configuration and Secret stores.

The controller checks for a current plan before each Mattermost write and again before publishing connection data. A pause or replacement stops later writes after the provider observes the change. A write already accepted by Mattermost can finish. If Mattermost creates an account and the provider loses the response before recording its ID, an operator needs to verify ownership before reconciliation can resume for that account.

The default unit tests use simulated API responses. The tagged installation fixture requires a disposable Mattermost server and TLS-verified PostgreSQL. Before rollout, its harness must verify that an ordinary staff member cannot grant people outside the approved audience access to managed channels, including after restart. Team Edition private channels ordinarily allow members to change channel membership. [Mattermost channel membership](https://github.com/mattermost/mattermost/blob/master/docs/main/end-user-guide/collaborate/channel-types.mdx)

Provider packaging, reviewed signature and provenance checks, and installation on Platform follow the source validation. Release the provider alone and verify its health and CRD establishment before applying an `Installation`.
