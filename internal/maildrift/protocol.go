// Package maildrift describes the disposable registration shared by the hourly
// checker and the protected mail drift exercise.
package maildrift

import "regexp"

const (
	ClientPrefix  = "mail-drift-exercise-"
	CapabilityLog = "The hourly mail check verified that no exercise registration is present."
	DetectedLog   = "Email configuration drift: the disposable mail exercise registration is present."
)

var clientIDPattern = regexp.MustCompile("^" + ClientPrefix + "[0-9]{5,20}-[0-9a-f]{16}$")

func IsExerciseClient(clientID string) bool {
	return clientIDPattern.MatchString(clientID)
}
