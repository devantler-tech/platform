// Package maildrift describes the disposable registration shared by the hourly
// checker and the protected mail drift exercise.
package maildrift

import "regexp"

// The registration prefix and check messages link a scheduled job to the
// protected exercise without disclosing registration identifiers.
const (
	ClientPrefix   = "mail-drift-exercise-"
	CapabilityLog  = "The hourly mail check verified that no exercise registration is present."
	DetectedLog    = "Email configuration drift: the disposable mail exercise registration is present."
	WriterVolume   = "drift-exercise-writer"
	WriterDir      = "/run/private-mail-drift"
	WriterConfig   = WriterDir + "/writer.conf"
	WriterUntilEnv = "PLATFORM_MAIL_DRIFT_WRITER_UNTIL"
)

var clientIDPattern = regexp.MustCompile("^" + ClientPrefix + "[0-9]{5,20}-[0-9a-f]{16}$")
var writerKeyPattern = regexp.MustCompile("^API_[A-Za-z0-9_-]{16,252}$")

// IsExerciseClient reports whether the client ID belongs to an exercise registration.
func IsExerciseClient(clientID string) bool {
	return clientIDPattern.MatchString(clientID)
}

// ValidWriterKey bounds the value that may be placed in a curl configuration.
func ValidWriterKey(key []byte) bool {
	return writerKeyPattern.Match(key)
}
