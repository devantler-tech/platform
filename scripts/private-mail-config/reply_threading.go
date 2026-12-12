package main

// replyThreadingName names the system Sieve script that replyThreading declares.
const replyThreadingName = "reply-threading"

// replyThreadingText gives a submitted message that starts a conversation its own
// Message-ID as References. Amazon SES replaces the Message-ID of every message it
// relays, so a reply names only the SES one, while References reaches the receiver
// unchanged and comes back in every reply (#6809).
//
// add_header writes one header above the message; the message's own bytes are never
// read back or written again, so nothing else in it can change. That is why a message
// that has References already is left alone: the server can change a header only by
// writing the whole message out again from what it parsed, and drops what it could
// not parse (a line in the headers without a colon, the rest of a line that starts
// like a MIME boundary). It is not needed there either: every reply repeats the
// References it answers, which the sent copy carries too.
//
// It acts only on exactly one Message-ID header with one plain identifier. The raw
// value has its folds replaced by spaces, and the pattern allows none inside the
// identifier and bounds its length, so it cannot add a second header, an empty
// reference or a line longer than mail allows. Nothing in it loops: the server has
// no time limit for a script.
//
// The server trims a stored script, so this text neither starts nor ends with
// white space.
const replyThreadingText = `require ["variables", "regex", "vnd.stalwart.expressions"];` + "\n\n" + replyThreadingBody

const replyThreadingBody = `if allof (
  not exists "References",
  string :regex "${header.message-id[*].raw}" "^ ?<[!-;=?-~]{1,900}>$"
) {
  set :replace " " "" "id" "${header.message-id.raw}";
  eval "add_header('References', id)";
}`

// replyThreading declares that script. Both schemas name these fields the same way.
func replyThreading() map[string]any {
	return map[string]any{"name": replyThreadingName, "isActive": true, "contents": replyThreadingText}
}

// replyThreadingStage runs the script at the DATA stage for a signed-in sender
// only, whichever way the message was submitted: webmail submits without a
// listener. Mail from other servers is not signed in, and delivery notices,
// reports and Sieve replies never reach this stage. When the script fails or is
// missing, the server accepts the message unchanged.
func replyThreadingStage() map[string]any {
	return map[string]any{"match": map[string]any{"0": map[string]any{"if": "authenticated_as != ''", "then": "'" + replyThreadingName + "'"}}, "else": "false"}
}
