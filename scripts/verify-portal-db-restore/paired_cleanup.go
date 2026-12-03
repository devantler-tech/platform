package main

// Inspect the run-specific creation marker saved before the namespace request.
// If the create response was lost, wait briefly for the bounded request before
// concluding that it wrote nothing. Never substitute a different recorded UID.
func (k client) cleanupPairedCreation(run, uid, mark string) error {
	if !digits.MatchString(run) || !pairedReplaySHA256.MatchString(mark) || uid != "" && !uuid.MatchString(uid) {
		return errRefused
	}
	namespace := pairedRestoreNamespace + run
	for attempt := range 7 {
		live, err := k.get("", "namespaces", namespace)
		if err != nil {
			return err
		}
		if live != nil {
			actual := str(live, "metadata", "uid")
			if str(live, "metadata", "annotations", pairedCreationMarkAnnotation) != mark || uid != "" && uid != actual {
				return errRefused
			}
			return k.cleanupPaired(run, actual)
		}
		if uid != "" {
			return k.cleanupPaired(run, uid)
		}
		if attempt < 6 {
			if err := k.pause(); err != nil {
				return err
			}
		}
	}
	if remaining, err := k.pairedReaderRemaining(run, namespace, ""); err != nil || remaining {
		return errRefused
	}
	if remaining, err := k.restoreVolumesRemaining(namespace); err != nil || remaining {
		return errRefused
	}
	return k.ctx.Err()
}

// cleanupPaired removes only the namespace UID recorded at creation. Its
// cluster-scoped reader is collected by its namespace owner reference.
func (k client) cleanupPaired(run, uid string) error {
	if !digits.MatchString(run) || !uuid.MatchString(uid) {
		return errRefused
	}
	namespace := pairedRestoreNamespace + run
	live, err := k.get("", "namespaces", namespace)
	if err != nil || live != nil && !ownsPairedCleanupResource(live, "v1", "Namespace", namespace, run) {
		return errRefused
	}
	if live != nil && (str(live, "metadata", "uid") != uid ||
		str(live, "metadata", "labels", "pod-security.kubernetes.io/enforce") != "restricted") {
		return errRefused
	}
	if _, err := k.pairedReaderRemaining(run, namespace, uid); err != nil {
		return err
	}
	if live != nil {
		if err := k.deleteRestoreNamespace(namespace, uid); err != nil {
			return err
		}
	}
	for range 120 {
		remaining, err := k.get("", "namespaces", namespace)
		if err != nil || remaining != nil {
			return errRefused
		}
		volumes, err := k.restoreVolumesRemaining(namespace)
		if err != nil {
			return err
		}
		readers, err := k.pairedReaderRemaining(run, namespace, uid)
		if err != nil {
			return err
		}
		if !volumes && !readers {
			current, err := k.get("", "namespaces", namespace)
			if err != nil || current != nil || k.ctx.Err() != nil {
				return errRefused
			}
			return nil
		}
		if err := k.pause(); err != nil {
			return err
		}
	}
	return errRefused
}

func (k client) pairedReaderRemaining(run, namespace, uid string) (bool, error) {
	found := false
	for _, resource := range []struct{ name, kind string }{
		{"clusterroles", "ClusterRole"},
		{"clusterrolebindings", "ClusterRoleBinding"},
	} {
		reader, err := k.get("", resource.name+"."+restoreRBAC, namespace)
		if err != nil {
			return false, err
		}
		if reader == nil {
			continue
		}
		if !ownsPairedCleanupResource(reader, restoreRBAC+"/v1", resource.kind, namespace, run) ||
			!pairedReaderHasOwner(reader, namespace, uid) {
			return false, errRefused
		}
		found = true
	}
	return found, nil
}

func pairedReaderHasOwner(reader object, namespace, uid string) bool {
	owners, _ := value(reader, "metadata", "ownerReferences").([]any)
	if len(owners) != 1 {
		return false
	}
	owner, _ := owners[0].(object)
	return str(owner, "apiVersion") == "v1" && str(owner, "kind") == "Namespace" &&
		str(owner, "name") == namespace && str(owner, "uid") == uid
}

func ownsPairedCleanupResource(o object, version, kind, name, run string) bool {
	return str(o, "apiVersion") == version && str(o, "kind") == kind && str(o, "metadata", "name") == name &&
		str(o, "metadata", "namespace") == "" && str(o, "metadata", "labels", ownerKey) == run &&
		str(o, "metadata", "labels", "app.kubernetes.io/managed-by") == "github-actions"
}
