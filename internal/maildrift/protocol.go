// Package maildrift describes the disposable registration shared by the hourly
// checker and the protected mail drift exercise.
package maildrift

import "regexp"

// The registration prefix and check messages link a scheduled job to the
// protected exercise without disclosing registration identifiers.
const (
	ClientPrefix  = "mail-drift-exercise-"
	CapabilityLog = "The hourly mail check verified that no exercise registration is present."
	DetectedLog   = "Email configuration drift: the disposable mail exercise registration is present."
)

var clientIDPattern = regexp.MustCompile("^" + ClientPrefix + "[0-9]{5,20}-[0-9a-f]{16}$")

// IsExerciseClient reports whether the client ID belongs to an exercise registration.
func IsExerciseClient(clientID string) bool {
	return clientIDPattern.MatchString(clientID)
}
