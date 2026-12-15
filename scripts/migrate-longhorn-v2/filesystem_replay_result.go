package main

import "time"

func filesystemReplayFinishedProcess(pod object, field, name, image string) bool {
	known, _ := value(pod, "status", field).([]any)
	if len(known) != 1 {
		return false
	}
	status, _ := known[0].(object)
	ended := valueObject(status, "state", "terminated")
	_, err := time.Parse(time.RFC3339, text(ended, "finishedAt"))
	return err == nil && value(ended, "exitCode") == float64(0) && text(ended, "reason") == "Completed" &&
		text(status, "name") == name && value(status, "restartCount") == float64(0) &&
		text(status, "imageID") == image
}
