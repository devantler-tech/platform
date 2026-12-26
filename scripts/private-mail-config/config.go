// private-mail-config prepares and verifies native configuration; public mail
// activation remains a separate deployment step.
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

var errConfiguration = errors.New("email configuration is incomplete or invalid")

type settings struct {
	RuntimeVersion       string   `json:"runtimeVersion,omitempty"`
	Domain               string   `json:"domain"`
	Hostname             string   `json:"hostname"`
	Maintainer           string   `json:"maintainer"`
	Agent                string   `json:"agent"`
	AgentPreviousName    string   `json:"agentPreviousName,omitempty"`
	Administrator        string   `json:"administrator"`
	MaintainerAliases    []string `json:"maintainerAliases,omitempty"`
	AgentAliases         []string `json:"agentAliases,omitempty"`
	UseForwardedClientIP bool     `json:"useForwardedClientIP,omitempty"`
	UseProxyClientIP     bool     `json:"useProxyClientIP,omitempty"`

	BookkeeperReceiptRouting bool `json:"bookkeeperReceiptRouting,omitempty"`
}
type inputs struct {
	settings
	administratorPassword, maintainerPassword, agentPassword string
	// The send-only SES SMTP login: an IAM access key ID and the SES SMTP
	// password derived from its secret (docs/adr/email-outbound-relay.md).
	relayUsername, relayPassword string
	accountIDs                   map[string]string
	// domainID is the mail domain's stored ID, or empty before the setup created it.
	domainID string
	// mailProxySource is the mail load balancer's private IPv4 address, given
	// only by the deployment's --mail-proxy-source flag, never by private input.
	mailProxySource string
	// webHostname is the server's public web host, given only by the
	// deployment's --web-hostname flag. The documents that set up mail apps
	// name it for JMAP and the DAV services. Without it they name the default
	// hostname for every service, as upstream does.
	webHostname string
	// webmailHostname is the webmail's public host, given only by the deployment's
	// --webmail-hostname flag. A 1.x server refuses a webmail that is not registered.
	webmailHostname string
	// oidcIssuer names the reviewed issuer for webmail and administration.
	oidcIssuer string
	// nativeOIDCInstalled records the managed application binding seen before replay.
	nativeOIDCInstalled bool
	// implicitSubmission serves submission with implicit TLS on 465. Only the
	// deployment's --hostname flag sets it; without it a stored listener is
	// removed (implicitSubmissionRemoval).
	implicitSubmission       bool
	enforceMTASTS            bool
	portalBookingAccount     bool
	bookkeeperSandboxMailbox bool
}

// senderAuth declares the inbound sender checks. SPF and reverse-IP judge the
// client address, which the inbound listener takes from its load balancer's
// PROXY header only when the deployment names that load balancer. Without it the
// address could be the load balancer's own, so those checks stay off and DMARC
// stays relaxed rather than refusing mail on a judgement of the wrong host. With
// it, SPF and reverse-IP stay relaxed (strict refuses a domain without SPF and a
// host without matching reverse DNS), and strict DMARC refuses a failing message
// only when its domain publishes reject.
func senderAuth(inbound func(value, otherwise string) map[string]any, realClientAddress bool) map[string]any {
	// Upstream keys these on local port 25, so even "off" is declared.
	off := func() map[string]any { return map[string]any{"match": map[string]any{}, "else": "disable"} }
	checks := map[string]any{
		"dkimVerify": inbound("relaxed", "disable"), "dmarcVerify": inbound("relaxed", "disable"),
		"arcVerify": inbound("relaxed", "disable"), "dkimStrict": true,
		"spfEhloVerify": off(), "spfFromVerify": off(), "reverseIpVerify": off(),
	}
	if realClientAddress {
		checks["dmarcVerify"] = inbound("strict", "disable")
		checks["spfEhloVerify"] = inbound("relaxed", "disable")
		checks["spfFromVerify"] = inbound("relaxed", "disable")
		checks["reverseIpVerify"] = inbound("relaxed", "disable")
	}
	return checks
}

var domainPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$`)
var localPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,31}$`)
var passwordPattern = regexp.MustCompile(`^[a-zA-Z0-9]{40,128}$`)
var relayUsernamePattern = regexp.MustCompile(`^AKIA[A-Z0-9]{16}$`)

const portalBookingName = "portal-booking"
const portalBookingDescription = "Managed portal appointment calendar service"
const bookkeeperSandboxName = "bookkeeper-sandbox"
const bookkeeperSandboxDescription = "Managed Bookkeeper synthetic receipt mailbox"

// validRelayPassword accepts only an SES SMTP password: version byte 4 and a
// 32-byte signature, Base64 encoded. A raw IAM secret key, or a truncated or
// wrapped value, would fail authentication only when mail is sent. The decoder
// skips line breaks, so the exact encoded length is checked first.
func validRelayPassword(password string) bool {
	decoded, err := base64.StdEncoding.Strict().DecodeString(password)
	return len(password) == 44 && err == nil && len(decoded) == 33 && decoded[0] == 0x04
}

// The outbound relay is fixed by the reviewed decision, not by private input.
// SES derives the SMTP password per region, so the host and the credential's
// region must change together.
const relayHost = "email-smtp.eu-central-1.amazonaws.com"

// relayPasswordPath is the serving container's file with the relay's password.
const relayPasswordPath = "/etc/private-mail-relay/password"

// render builds staged settings and account changes from validated private inputs.
func render(v inputs) ([]byte, error) {
	profile, err := schemaFor(v.RuntimeVersion)
	if err != nil {
		return nil, errConfiguration
	}
	if v.BookkeeperReceiptRouting && !profile.v1 {
		return nil, errConfiguration
	}
	if (v.portalBookingAccount || v.bookkeeperSandboxMailbox) && !profile.v1 {
		return nil, errConfiguration
	}
	if v.UseForwardedClientIP && v.UseProxyClientIP {
		return nil, errConfiguration
	}
	if v.mailProxySource != "" && !validMailProxySource(v.mailProxySource) {
		return nil, errConfiguration
	}
	// The default hostname comes from the settings or, taking precedence, from
	// the deployment's --hostname flag; both pass the same check.
	if !domainPattern.MatchString(v.Domain) || strings.HasSuffix(v.Domain, ".invalid") || len(v.Domain) > 200 || !hostnameUnder(v.Hostname, v.Domain) {
		return nil, errConfiguration
	}
	if v.webHostname != "" && !hostnameUnder(v.webHostname, v.Domain) {
		return nil, errConfiguration
	}
	if v.webmailHostname != "" && !hostnameUnder(v.webmailHostname, v.Domain) {
		return nil, errConfiguration
	}
	if v.oidcIssuer != "" && (!profile.v1 || !hostnameUnder(oidcIssuerHost(v.oidcIssuer), v.Domain) ||
		v.webHostname == "" || v.webmailHostname == "" || v.webHostname == v.webmailHostname) {
		return nil, errConfiguration
	}
	accountNames := []string{v.Maintainer, v.Agent, v.Administrator}
	if v.portalBookingAccount {
		accountNames = append(accountNames, portalBookingName)
	}
	if v.bookkeeperSandboxMailbox {
		accountNames = append(accountNames, bookkeeperSandboxName)
	}
	agentAliases := v.AgentAliases
	if v.AgentPreviousName != "" {
		if len(agentAliases) > 1 || (len(agentAliases) == 1 && agentAliases[0] != v.AgentPreviousName) {
			return nil, errConfiguration
		}
		// When retained as an alias, the previous primary is already validated and reserved below.
		agentAliases = nil
		accountNames = append(accountNames, v.AgentPreviousName)
	}
	seen := map[string]bool{}
	for _, name := range accountNames {
		if !localPattern.MatchString(name) || strings.Contains(name, "..") || strings.HasSuffix(name, ".") || seen[name] {
			return nil, errConfiguration
		}
		seen[name] = true
	}
	for _, aliases := range [][]string{v.MaintainerAliases, agentAliases} {
		if len(aliases) > 16 {
			return nil, errConfiguration
		}
		for _, name := range aliases {
			if !localPattern.MatchString(name) || strings.Contains(name, "..") || strings.HasSuffix(name, ".") || seen[name] {
				return nil, errConfiguration
			}
			seen[name] = true
		}
	}
	manageAccountPasswords := v.oidcIssuer == ""
	if manageAccountPasswords {
		seen = map[string]bool{}
		for _, password := range []string{v.administratorPassword, v.maintainerPassword, v.agentPassword} {
			if !passwordPattern.MatchString(password) || seen[password] {
				return nil, errConfiguration
			}
			seen[password] = true
		}
	}
	if !relayUsernamePattern.MatchString(v.relayUsername) || !validRelayPassword(v.relayPassword) {
		return nil, errConfiguration
	}
	// Expression values contain only the validated conservative address alphabet.
	applicationDigest, err := pinnedApplicationDigestFor(v.RuntimeVersion)
	if err != nil {
		return nil, errConfiguration
	}
	agent := v.Agent + "@" + v.Domain
	recipient := v.Maintainer + "@" + v.Domain
	expression := func(value string) map[string]any { return map[string]any{"match": map[string]any{}, "else": value} }
	inbound := func(value, otherwise string) map[string]any {
		return map[string]any{"match": map[string]any{"0": map[string]any{"if": "listener == 'smtp-inbound'", "then": value}}, "else": otherwise}
	}
	// Durations are milliseconds.
	const day = int64(24 * 60 * 60 * 1000)
	throttle := func(description string, key map[string]bool, match map[string]any, count, period int64) map[string]any {
		return map[string]any{"description": description, "enable": true, "key": key, "match": match, "rate": map[string]any{"count": count, "period": period}}
	}
	account := func(name, password, role string) map[string]any {
		value := map[string]any{"@type": "User", "name": name, "domainId": "#domain", "roles": map[string]any{"@type": role}}
		if manageAccountPasswords {
			value["credentials"] = map[string]any{"0": map[string]any{"@type": "Password", "secret": password}}
		}
		return value
	}
	administrator := account(v.Administrator, v.administratorPassword, "Admin")
	// Replaying the local baseline must recover its managed administrator even
	// after a later identity cutover has suspended the ordinary account.
	administrator["permissions"] = map[string]any{"@type": "Inherit"}
	maintainer := account(v.Maintainer, v.maintainerPassword, "User")
	// Fresh recovery has no generated Role objects. Replace makes the declared
	// mailbox independent of role defaults and excludes administrative grants.
	maintainer["permissions"] = map[string]any{"@type": "Replace", "enabledPermissions": mailboxPermissionsFor(profile), "disabledPermissions": map[string]bool{}}
	if v.MaintainerAliases != nil {
		maintainer["aliases"] = receivingAliasesFor(v.MaintainerAliases, "#domain", profile.aliasEnabled)
	}
	agents := account(v.Agent, v.agentPassword, "User")
	if v.AgentAliases != nil || v.AgentPreviousName != "" {
		agents["aliases"] = receivingAliasesFor(v.AgentAliases, "#domain", profile.aliasEnabled)
	}
	newAccounts := map[string]any{}
	var accountUpdates []map[string]any
	for _, item := range []struct {
		ref, name, password string
		value               map[string]any
	}{
		{"administrator", v.Administrator, v.administratorPassword, administrator},
		{"maintainer", v.Maintainer, v.maintainerPassword, maintainer},
		{"agents", v.Agent, v.agentPassword, agents},
	} {
		if id := v.accountIDs[item.name]; id != "" {
			delete(item.value, "credentials")
			if manageAccountPasswords {
				item.value["credentials/0/secret"] = item.password
			}
			accountUpdates = append(accountUpdates, map[string]any{"@type": "update", "object": "Account", "id": id, "value": item.value})
		} else {
			newAccounts[item.ref] = item.value
		}
	}
	if v.portalBookingAccount {
		// Native app passwords are enrolled separately. Neither creation nor
		// reconciliation provisions a normal password or replaces credentials.
		booking := map[string]any{
			"@type": "User", "name": portalBookingName, "domainId": "#domain",
			"description": portalBookingDescription, "roles": map[string]any{"@type": "User"},
			"permissions": map[string]any{
				"@type": "Replace",
				"enabledPermissions": map[string]bool{
					"authenticate": true, "jmapPrincipalGetAvailability": true,
					"davCalPropFind": true, "davCalGet": true, "davCalPut": true, "davCalDelete": true,
				},
			},
		}
		if id := v.accountIDs[portalBookingName]; id != "" {
			accountUpdates = append(accountUpdates, map[string]any{"@type": "update", "object": "Account", "id": id, "value": booking})
		} else {
			newAccounts["portalBooking"] = booking
		}
	}
	if v.bookkeeperSandboxMailbox {
		// A protected fixture import supplies this mailbox. Disabling mail
		// delivery keeps messages sent to its address out of the sandbox.
		mailbox := map[string]any{
			"@type": "User", "name": bookkeeperSandboxName, "domainId": "#domain",
			"description": bookkeeperSandboxDescription, "roles": map[string]any{"@type": "User"},
			"permissions": map[string]any{
				"@type": "Replace",
				"enabledPermissions": map[string]bool{
					"authenticate": true, "jmapMailboxGet": true, "jmapEmailQuery": true,
					"jmapEmailGet": true, "jmapBlobGet": true, "jmapEmailUpdate": true,
				},
				"disabledPermissions": map[string]bool{"emailReceive": true},
			},
		}
		if id := v.accountIDs[bookkeeperSandboxName]; id != "" {
			accountUpdates = append(accountUpdates, map[string]any{"@type": "update", "object": "Account", "id": id, "value": mailbox})
		} else {
			newAccounts["bookkeeperSandbox"] = mailbox
		}
	}
	agentID := v.accountIDs[v.Agent]
	if agentID == "" {
		agentID = "#agents"
	}
	permissions := map[string]bool{}
	for _, name := range []string{"authenticate", "emailSend", "emailReceive", "jmapMailboxGet", "jmapMailboxChanges", "jmapMailboxQuery", "jmapMailboxQueryChanges", "jmapThreadGet", "jmapThreadChanges", "jmapEmailGet", "jmapEmailChanges", "jmapEmailQuery", "jmapEmailQueryChanges", "jmapBlobGet"} {
		permissions[name] = true
	}
	listener := func(name, protocol, bind string, tls, implicit bool) map[string]any {
		return map[string]any{"name": name, "protocol": protocol, "bind": map[string]bool{bind: true}, "useTls": tls, profile.implicitTLS: implicit}
	}
	clientProxy := listener("client-proxy", "http", "127.0.0.1:18081", false, false)
	proxyTrust := map[string]bool{}
	if v.UseProxyClientIP {
		proxyTrust["127.0.0.1"] = true
	}
	// Only this dedicated local listener consumes a transport identity. Do not
	// exempt a shared intermediary through global proxy or allowed-IP settings.
	clientProxy["overrideProxyTrustedNetworks"] = proxyTrust
	// The public mail listeners take a client address only from the mail
	// server's own load balancer, never from the shared gateway or a peer. The
	// trust is always written, so removing the address also removes the trust.
	mailProxyTrust := map[string]bool{}
	if v.mailProxySource != "" {
		mailProxyTrust[v.mailProxySource] = true
	}
	mailListener := func(name, protocol, bind string, implicit bool) map[string]any {
		value := listener(name, protocol, bind, true, implicit)
		value["overrideProxyTrustedNetworks"] = mailProxyTrust
		return value
	}
	upsert := func(object string, match []string, value any) map[string]any {
		return map[string]any{"@type": "upsert", "object": object, "matchOn": match, "value": value}
	}
	update := func(object string, value any) map[string]any {
		return map[string]any{"@type": "update", "object": object, "value": value}
	}
	listeners := map[string]any{
		"client-proxy": clientProxy,
		"management":   listener("management", "http", "0.0.0.0:8080", false, false),
		"inbound":      mailListener("smtp-inbound", "smtp", "0.0.0.0:1025", false),
		"submission":   mailListener("submission", "smtp", "0.0.0.0:1587", false),
		"imap":         mailListener("imaps", "imap", "0.0.0.0:1993", true),
	}
	if v.implicitSubmission {
		// Implicit-TLS submission (RFC 8314), served on 465.
		listeners["submissions"] = mailListener(implicitSubmissionListener, "smtp", "0.0.0.0:1465", true)
	}
	systemScripts := map[string]any{replyThreadingName: replyThreading()}
	dataScript := replyThreadingStage()
	if v.BookkeeperReceiptRouting {
		systemScripts, dataScript = bookkeeperReceiptRouting(v)
	}
	stageData := map[string]any{
		"addAuthResultsHeader": inbound("true", "false"), "addReceivedHeader": inbound("true", "false"),
		"addReturnPathHeader": inbound("true", "false"), "script": dataScript,
	}
	senderChecks := senderAuth(inbound, v.mailProxySource != "")
	// The server signs nothing it sends; Amazon SES signs every relayed message.
	// Upstream signs a signed-in sender's mail, delivery notices, Sieve replies and
	// reports, each with two self-made keys (Ed25519 and RSA), and SES refuses a
	// message with two DKIM-Signature headers ("Duplicate header"). "false" is
	// upstream's own value for "do not sign". A sender's mail is set on SenderAuth
	// in 0.16.27 and on MtaStageData in the 1.x schema.
	if profile.v1 {
		stageData["dkimSignDomain"] = expression("false")
	} else {
		senderChecks["dkimSignDomain"] = expression("false")
	}
	operations := []map[string]any{
		// Match the tagged variant so replay keeps the same console tracer. A
		// second matching tracer is refused by the native CLI, never chosen by age.
		upsert("Tracer", []string{"@type"}, map[string]any{"email-console": map[string]any{
			"@type": "Stdout", "enable": true, "level": "info", "lossy": false,
			"buffered": false, "ansi": false, "multiline": false, "eventsPolicy": "include",
			"events": map[string]bool{
				"server.startup": true, "server.shutdown": true, "server.startup-error": true, "server.thread-error": true,
				"network.listen-start": true, "network.listen-stop": true, "network.listen-error": true, "network.bind-error": true,
				"resource.error": true, "resource.not-found": true, "resource.bad-parameters": true, "resource.application-unpacked": true,
				"store.rocksdb-error": true,
				// Bans and blocked addresses name only an address. Sign-in and mail
				// activity stay out of the console log.
				"security.authentication-ban": true, "security.abuse-ban": true, "security.scan-ban": true,
				"security.loiter-ban": true, "security.ip-blocked": true,
			},
		}}),
	}
	operations = append(operations, nativeOIDCPlan(v)...)
	operations = append(operations, upsert("Domain", []string{"name"}, map[string]any{"domain": map[string]any{"name": v.Domain, profile.domainEnabled: true, "allowRelaying": false, "catchAllAddress": nil, "subAddressing": map[string]any{"@type": "Disabled"}, "dkimManagement": manualSigningKeys(), "dnsManagement": map[string]any{"@type": "Manual"}}}))
	if len(newAccounts) != 0 {
		operations = append(operations, map[string]any{"@type": "create", "object": "Account", "value": newAccounts})
	}
	operations = append(operations, accountUpdates...)
	if !v.implicitSubmission {
		// Without --hostname no implicit-TLS listener is declared, and one a
		// flagged setup stored is removed. The native CLI runs removals first.
		operations = append(operations, implicitSubmissionRemoval())
	}
	if v.domainID != "" {
		operations = append(operations, signingKeyRemoval(v.domainID))
	}
	webAdmin := map[string]any{
		"description": "Stalwart Web Interface", profile.applicationEnabled: true,
		"resourceUrl": "file://" + applicationAssetPath(applicationDigest), profile.applicationInterval: int64(30 * 24 * 60 * 60 * 1000),
		"urlPrefix": map[string]bool{"/admin": true, "/account": true}, "unpackDirectory": nil, "oauthClientId": nil,
	}
	if v.nativeOIDCInstalled {
		webAdmin["oauthScopes"] = map[string]bool{}
	}
	if v.oidcIssuer != "" {
		webAdmin["oauthClientId"] = nativeOIDCClientID
		webAdmin["oauthScopes"] = map[string]bool{"urn:stalwart:oauth:scope:full": true}
	}
	mtaStsMode := "testing"
	if v.enforceMTASTS {
		mtaStsMode = "enforce"
	}
	operations = append(operations, []map[string]any{
		// Address the exact ID returned by the upsert and replace the whole
		// tagged permission object; a second upsert can reuse a stale lookup.
		map[string]any{"@type": "update", "object": "Account", "id": agentID, "value": map[string]any{"permissions": map[string]any{"@type": "Replace", "enabledPermissions": permissions, "disabledPermissions": map[string]bool{}}}},
		upsert("Certificate", []string{"certificate"}, map[string]any{"mail-tls": map[string]any{
			"certificate": map[string]any{"@type": "File", "filePath": "/etc/stalwart/tls/tls.crt"},
			"privateKey":  map[string]any{"@type": "File", "filePath": "/etc/stalwart/tls/tls.key"},
		}}),
		update("SystemSettings", map[string]any{"defaultHostname": v.Hostname, "defaultDomainId": "#domain", "defaultCertificateId": "#mail-tls", "proxyTrustedNetworks": map[string]bool{}, "services": advertisedServices(v.webHostname)}),
		// Senders fetch this policy for the mail host. A deployment that changes
		// the policy also changes the published record id.
		update("MtaSts", map[string]any{"mode": mtaStsMode, "maxAge": 7 * day, "mxHosts": map[string]bool{v.Hostname: true}}),
		// Named listeners are prepared while the recovery-only process ignores them.
		// Public activation separately removes recovery mode and supplies TLS files.
		upsert("NetworkListener", []string{"name"}, listeners),
		// Sign-in and sender checks cover every submission listener alike.
		update("MtaStageAuth", map[string]any{
			"saslMechanisms": map[string]any{"match": map[string]any{"0": map[string]any{"if": onSubmission() + " && is_tls", "then": "[plain, login]"}}, "else": "false"},
			"require":        expression(onSubmission()), "mustMatchSender": expression("true"),
		}),
		update("MtaStageMail", map[string]any{
			"isSenderAllowed": expression(offSubmission() + " || authenticated_as != ''"),
			"rewrite":         expression("false"), "script": expression("false"),
		}),
		update("MtaStageRcpt", map[string]any{
			"rewrite": map[string]any{"match": map[string]any{
				"0": map[string]any{"if": "authenticated_as == '" + agent + "' && rcpt == '" + recipient + "'", "then": "'" + recipient + "'"},
				"1": map[string]any{"if": "authenticated_as == '" + agent + "'", "then": "'denied@example.invalid'"},
			}, "else": "false"},
			"allowRelaying": expression("authenticated_as != '' && (authenticated_as != '" + agent + "' || rcpt == '" + recipient + "')"),
			"script":        expression("false"),
		}),
		// The server's upload endpoint does not honor the JMAP mutation permission
		// list. It is refused everywhere except the maintainer's own upload URL,
		// so webmail can attach files and save filters (uploadRule).
		update("Http", httpSettings(v, profile)),
		upsert("Application", []string{"description"}, map[string]any{"webadmin": webAdmin}),
		upsert("SieveSystemScript", []string{"name"}, systemScripts),
		// Upstream keys these on local port 25; the inbound listener is 1025.
		update("MtaStageData", stageData),
		update("MtaStageEhlo", map[string]any{"rejectNonFqdn": inbound("true", "false")}),
		update("MtaExtensions", map[string]any{"vrfy": expression("false"), "expn": expression("false")}),
		// Verification takes bare constants: a quoted value is ignored and the
		// server falls back to relaxed on every listener.
		update("SenderAuth", senderChecks),
		// Bans expire after a day; upstream bans never expire.
		update("Security", map[string]any{"authBanPeriod": day, "abuseBanPeriod": day, "loiterBanPeriod": day, "scanBanPeriod": day}),
		// Without egress Pyzor lookups only time out, and they would also send
		// message digests to a third party.
		update("SpamPyzor", map[string]any{"enable": false}),
		update("SpamClassifier", map[string]any{"holdSamplesFor": 30 * day}),
		// Failure reports carry message content to whoever a sender's domain names.
		update("DmarcReportSettings", map[string]any{
			"failureSendFrequency":    expression("false"),
			"aggregateDkimSignDomain": expression("false"), "failureDkimSignDomain": expression("false"),
		}),
		update("DkimReportSettings", map[string]any{"sendFrequency": expression("false"), "dkimSignDomain": expression("false")}),
		update("SpfReportSettings", map[string]any{"sendFrequency": expression("false"), "dkimSignDomain": expression("false")}),
		// The rest of what the server writes itself: delivery notices, TLS reports
		// and Sieve replies (vacation and redirects).
		update("DsnReportSettings", map[string]any{"dkimSignDomain": expression("false")}),
		update("TlsReportSettings", map[string]any{"dkimSignDomain": expression("false")}),
		update("SieveSystemInterpreter", map[string]any{"dkimSignDomain": expression("false")}),
		// A redirect keeps its author's From, so Amazon SES refuses it, and the server tells
		// nobody. Without one the message stays in the mailbox.
		update("SieveUserInterpreter", map[string]any{"dkimSignDomain": expression("false"), "maxRedirects": 0}),
		update("DataRetention", map[string]any{"expungeTrashAfter": 30 * day}),
		// The server seeds the first two only into an empty collection, so all
		// three are declared to keep a fresh store equal to production.
		upsert("MtaInboundThrottle", []string{"description"}, map[string]any{
			"sender-ip":        throttle("Sender IP throttle", map[string]bool{"remoteIp": true}, expression("true"), 5, 1000),
			"sender-recipient": throttle("Sender address to recipient throttle", map[string]bool{"senderDomain": true, "rcpt": true}, expression("true"), 25, 60*60*1000),
			"submission-account": throttle("Submission per account", map[string]bool{"authenticatedAs": true},
				map[string]any{"match": map[string]any{"0": map[string]any{"if": onSubmission(), "then": "true"}}, "else": "false"}, 100, 60*60*1000),
		}),
		// Every remote delivery leaves through the SES relay on 587 with required,
		// verified STARTTLS. Name both explicitly: the server falls back to direct
		// MX delivery for an unknown route and to opportunistic TLS for an unknown
		// TLS strategy, and its default TLS expression drops certificate checks
		// after a TLS error. DANE and MTA-STS describe recipient domains, not this
		// fixed next hop.
		upsert("MtaTlsStrategy", []string{"name"}, map[string]any{"ses-tls": map[string]any{
			"name": "ses-tls", "startTls": "require", "allowInvalidCerts": false, "dane": "disable", "mtaSts": "disable",
		}}),
		upsert("MtaRoute", []string{"name"}, map[string]any{"ses": map[string]any{
			"@type": "Relay", "name": "ses", profile.relayHostField: relayHost, "port": 587, "protocol": "smtp",
			"implicitTls": false, "allowInvalidCerts": false, "authUsername": v.relayUsername,
			// The server sends without AUTH when the file is missing, so its pod
			// requires the Secret. The setup refuses a malformed password before
			// the server starts.
			"authSecret": map[string]any{"@type": "File", "filePath": relayPasswordPath},
		}}),
		update("MtaOutboundStrategy", map[string]any{
			"route": map[string]any{"match": map[string]any{"0": map[string]any{"if": "is_local_domain(rcpt_domain)", "then": "'local'"}}, "else": "'ses'"},
			"tls":   expression("'ses-tls'"),
		}),
		update("Imap", map[string]any{"allowPlainTextAuth": false}),
	}...)
	// The spam filter imports the image's copy of the pinned rules, not the
	// unpinned upstream release that egress blocks.
	rulesPath := spamRulesPath
	if profile.v1 {
		rulesPath = spamRulesV1Path
		operations = append(operations,
			// 0.16 has neither. Upstream learns outside senders' keys from their mail and
			// looks up their certificates, and shows every account when the others are busy.
			update("Encryption", map[string]any{"gatewayEnable": false, "harvestKeys": expression("false")}),
			update("Calendar", map[string]any{"shareFreeBusy": false}),
			// The server looks up the network and country of each address in lists it
			// downloads, and egress blocks the download. Nothing here uses them. "Disabled"
			// is the default, which an empty store does not keep: the server then adds its
			// own sources at its first start. A lookup that names no source is kept.
			update("Asn", map[string]any{"@type": "Resource", "asnUrls": map[string]any{}, "geoUrls": map[string]any{}}),
		)
		if v.oidcIssuer == "" {
			operations = append(operations, webmailRegistration(v.webmailHostname)...)
		}
	}
	operations = append(operations, update("SpamSettings", map[string]any{"spamFilterRulesUrl": "file://" + rulesPath}))
	var output bytes.Buffer
	encoder := json.NewEncoder(&output)
	encoder.SetEscapeHTML(false)
	for _, operation := range operations {
		if encoder.Encode(operation) != nil {
			return nil, errConfiguration
		}
	}
	return output.Bytes(), nil
}
