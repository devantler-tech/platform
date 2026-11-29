package main

// manualSigningKeys keeps the mail domain from making signing keys. Upstream's
// Automatic makes two at the first normal start. Amazon SES signs every relayed
// message and no signing setting here uses a key, so a stored key could only be used
// after a setting changed by hand, and SES would then refuse the mail.
func manualSigningKeys() map[string]any { return map[string]any{"@type": "Manual"} }

// signingKeyRemoval removes every signing key of the mail domain, such as the two an
// earlier setup's Automatic domain made: Manual makes none, but keeps the stored ones.
// The domain's own ID is the filter, so another domain's key is never matched, and a
// fresh store, which has no such domain yet, needs no removal. The removal is
// idempotent, runs before the rest of the plan, and touches nothing outside the
// server: the domain's DNS is Manual, so the server publishes no record for a key.
// The readback then requires that no key of the domain remains, so the drift check
// reports one that was made by hand.
func signingKeyRemoval(domainID string) map[string]any {
	return map[string]any{"@type": "destroy", "object": "DkimSignature", "value": map[string]any{"domainId": domainID}}
}
