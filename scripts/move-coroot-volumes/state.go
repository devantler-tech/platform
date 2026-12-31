package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// mark is on everything this program makes. On a new volume it names the claim whose files the
	// volume holds, and is set only once all five copies are proved to be complete.
	mark = "storage.platform.devantler.tech/coroot-move"
	// previous names the old volume, on the new volume and on the new claim.
	previous = "storage.platform.devantler.tech/previous-volume"
	// temporary is the end of the name under which a new volume is filled.
	temporary = "-v2"
)

// part is one of the five claims and how far it is.
type part struct {
	name string
	// size is what the old volume really has, which can be more than the manifests ask for.
	size string
	// claim is what has the final name now. It is nil once the old claim is deleted.
	claim *unstructured.Unstructured
	// filled is the new volume with the complete copy, and handle its name in Longhorn.
	filled *unstructured.Unstructured
	handle string
	old    string
}

func (p part) moved() bool {
	return p.claim != nil && p.filled != nil && p.claim.GetDeletionTimestamp() == nil &&
		text(*p.claim, "spec", "storageClassName") == newClass && text(*p.claim, "spec", "volumeName") == p.filled.GetName()
}

func (p part) untouched() bool {
	return p.claim != nil && p.claim.GetDeletionTimestamp() == nil && text(*p.claim, "spec", "storageClassName") == oldClass
}

type state []part

func (s state) done() bool { return !slices.ContainsFunc(s, func(p part) bool { return !p.moved() }) }

// swapping says that an old claim is gone, so there is only the way forward.
func (s state) swapping() bool {
	return slices.ContainsFunc(s, func(p part) bool { return !p.untouched() })
}

// state reads the five claims. It refuses anything that this program cannot have left behind.
func (o operation) state(ctx context.Context) (state, error) {
	filled, err := o.kube.Resource(volumes).List(ctx, metav1.ListOptions{LabelSelector: mark})
	if err != nil {
		return nil, fmt.Errorf("list the new volumes: %w", err)
	}
	var s state
	for _, name := range slices.Sorted(maps.Keys(owners)) {
		p := part{name: name}
		p.claim, err = o.kube.Resource(claims).Namespace(space).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			p.claim = nil
		} else if err != nil {
			return nil, fmt.Errorf("read claim %s: %w", name, err)
		}
		for i := range filled.Items {
			volume := &filled.Items[i]
			if volume.GetLabels()[mark] != name {
				continue
			}
			if p.filled != nil {
				return nil, fmt.Errorf("two new volumes hold a copy for %s", name)
			}
			p.filled, p.handle, p.old = volume, text(*volume, "spec", "csi", "volumeHandle"), volume.GetAnnotations()[previous]
			p.size = text(*volume, "spec", "capacity", "storage")
		}
		if p.untouched() {
			p.old = text(*p.claim, "spec", "volumeName")
			old, err := o.kube.Resource(volumes).Get(ctx, p.old, metav1.GetOptions{})
			if err != nil {
				return nil, fmt.Errorf("read the old volume of %s: %w", name, err)
			}
			p.size = text(*old, "spec", "capacity", "storage")
			if text(*p.claim, "status", "phase") != "Bound" || text(*old, "status", "phase") != "Bound" ||
				text(*old, "spec", "claimRef", "uid") != string(p.claim.GetUID()) || text(*old, "spec", "csi", "driver") != oldDriver ||
				text(*old, "spec", "storageClassName") != oldClass {
				return nil, fmt.Errorf("claim %s does not hold a volume on the old storage", name)
			}
			if text(*old, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
				return nil, fmt.Errorf("the old volume of %s would be deleted with its claim", name)
			}
		} else if p.filled == nil {
			return nil, fmt.Errorf("claim %s is not on the old storage, and there is no copy that this program made", name)
		} else if !p.moved() && p.claim != nil && p.claim.GetDeletionTimestamp() == nil {
			return nil, fmt.Errorf("claim %s holds another volume than the copy", name)
		}
		s = append(s, p)
	}
	return s, nil
}

// original requires that all five old claims are in place.
func (s state) original() error {
	if len(s) != len(owners) || s.swapping() {
		return errors.New("an old claim is missing")
	}
	return nil
}
