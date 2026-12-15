// Package restoreproof reads the Kubernetes observations used by restore proofs.
package restoreproof

// Value reads a path from a decoded Kubernetes object and returns nil when it is absent.
func Value(object map[string]any, path ...string) any {
	var value any = object
	for _, key := range path {
		fields, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = fields[key]
	}
	return value
}

// String returns the observed string at path or an empty string.
func String(object map[string]any, path ...string) string {
	value, _ := Value(object, path...).(string)
	return value
}

// Number returns the observed JSON number at path as an int or zero.
func Number(object map[string]any, path ...string) int {
	value, _ := Value(object, path...).(float64)
	return int(value)
}

// Ready reports whether the given condition has the Kubernetes status True.
func Ready(object map[string]any, kind string) bool {
	conditions, _ := Value(object, "status", "conditions").([]any)
	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		if condition["type"] == kind && condition["status"] == "True" {
			return true
		}
	}
	return false
}
