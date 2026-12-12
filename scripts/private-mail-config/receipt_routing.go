package main

import (
	"strconv"
	"strings"
)

const (
	bookkeeperRoutingScript = "bookkeeper-receipt-routing"
	bookkeeperStripScript   = "strip-bookkeeper-receipt-header"
	bookkeeperStripHeader   = `if exists "X-Bookkeeper-Supplier-Verified" {
  deleteheader "X-Bookkeeper-Supplier-Verified";
}`
)

// bookkeeperReceiptRouting reserves the routing header at the DATA stage.
// Only verified inbound deliveries to the maintainer may receive it. The
// maintainer's own filter still chooses the approved exact senders and PDFs.
func bookkeeperReceiptRouting(v inputs) (map[string]any, map[string]any) {
	recipients := []string{strconv.Quote(v.Maintainer + "@" + v.Domain)}
	for _, alias := range v.MaintainerAliases {
		recipients = append(recipients, strconv.Quote(alias+"@"+v.Domain))
	}
	inbound := `require ["envelope", "variables", "relational", "comparator-i;ascii-numeric", "editheader", "vnd.stalwart.expressions"];` +
		"\n\n" + bookkeeperStripHeader + "\n\n" + `if allof(
  envelope :is "to" [` + strings.Join(recipients, ",") + `],
  address :count "eq" :comparator "i;ascii-numeric" "From" "1",
  string :is "${env.dmarc.result}" "pass",
  string :is "${env.spam.is_spam}" "0",
  address :domain :matches "From" "*"
) {
  set :lower "receipt_domain" "${1}";
  if eval "is_intersect(env.dkim.domains, [receipt_domain])" {
    eval "add_header('X-Bookkeeper-Supplier-Verified', receipt_domain)";
  }
}`
	authenticated := replyThreading()
	authenticated["contents"] = `require ["variables", "regex", "vnd.stalwart.expressions", "editheader"];` +
		"\n\n" + bookkeeperStripHeader + "\n\n" + replyThreadingBody

	scripts := map[string]any{
		replyThreadingName: authenticated,
		bookkeeperRoutingScript: map[string]any{
			"name": bookkeeperRoutingScript, "isActive": true, "contents": inbound,
		},
		bookkeeperStripScript: map[string]any{
			"name": bookkeeperStripScript, "isActive": true,
			"contents": `require ["editheader"];` + "\n\n" + bookkeeperStripHeader,
		},
	}
	stage := map[string]any{
		"match": map[string]any{
			"0": map[string]any{"if": "authenticated_as != ''", "then": "'" + replyThreadingName + "'"},
			"1": map[string]any{"if": "listener == 'smtp-inbound'", "then": "'" + bookkeeperRoutingScript + "'"},
		},
		"else": "'" + bookkeeperStripScript + "'",
	}
	return scripts, stage
}
