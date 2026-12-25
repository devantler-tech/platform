package main

import (
	"context"
	"errors"
)

// observeCNPGMigration is a protected read-only step, not cutover clearance.
func observeCNPGMigration(ctx context.Context, c client, target, source string) (cnpgObservation, error) {
	return observeCNPGMigrationWithRetention(ctx, c, target, source, "")
}

func observeCNPGMigrationWithRetention(ctx context.Context, c client, target, source, retainedStandby string) (cnpgObservation, error) {
	return observeCNPGMigrationForMode(ctx, c, target, source, retainedStandby, false)
}

func observeServingCNPGMigration(ctx context.Context, c client, target, source string) (cnpgObservation, error) {
	return observeCNPGMigrationForMode(ctx, c, target, source, "", true)
}

func observeCNPGMigrationForMode(ctx context.Context, c client, target, source, retainedStandby string, readOnlyStreamStage bool) (cnpgObservation, error) {
	var selected cnpgSource
	for _, candidate := range cnpgSources() {
		if candidate.Name == target {
			selected = candidate
		}
	}
	if selected.Name == "" {
		return cnpgObservation{}, errors.New("the selected database is outside this migration")
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return cnpgObservation{}, err
	}
	before, err := c.readCNPGObservationForMode(ctx, selected, retainedStandby, readOnlyStreamStage)
	if err != nil {
		return cnpgObservation{}, err
	}
	if err = c.readCNPGPhysicalState(ctx, &before); err != nil {
		return cnpgObservation{}, err
	}
	final, err := c.readCNPGPhysicalSnapshotForMode(ctx, selected, retainedStandby, readOnlyStreamStage)
	if err != nil {
		return cnpgObservation{}, err
	}
	if err = validateCNPGObservation(before, final); err != nil {
		return cnpgObservation{}, err
	}
	if err = sourceCurrent(ctx, c.run, source); err != nil {
		return cnpgObservation{}, err
	}
	return final, nil
}

// Read roles and pod identities after the last physical-state probe so a
// promotion started during that probe is visible to snapshot validation.
func (c client) readCNPGPhysicalSnapshot(ctx context.Context, selected cnpgSource, retainedStandby string) (cnpgObservation, error) {
	return c.readCNPGPhysicalSnapshotForMode(ctx, selected, retainedStandby, false)
}

func (c client) readCNPGPhysicalSnapshotForMode(ctx context.Context, selected cnpgSource, retainedStandby string, readOnlyStreamStage bool) (cnpgObservation, error) {
	observation, err := c.readCNPGObservationForMode(ctx, selected, retainedStandby, readOnlyStreamStage)
	if err != nil {
		return cnpgObservation{}, err
	}
	if err = c.readCNPGPhysicalState(ctx, &observation); err != nil {
		return cnpgObservation{}, err
	}
	final, err := c.readCNPGObservationForMode(ctx, selected, retainedStandby, readOnlyStreamStage)
	if err != nil {
		return cnpgObservation{}, err
	}
	final.States = observation.States
	return final, nil
}

// readCNPGObservation obtains an unfiltered complete namespace Pod inventory.
func (c client) readCNPGObservation(ctx context.Context, selected cnpgSource) (cnpgObservation, error) {
	return c.readCNPGObservationWithRetention(ctx, selected, "")
}

func (c client) readCNPGObservationWithRetention(ctx context.Context, selected cnpgSource, retainedStandby string) (cnpgObservation, error) {
	return c.readCNPGObservationForMode(ctx, selected, retainedStandby, false)
}

func (c client) readCNPGObservationForMode(ctx context.Context, selected cnpgSource, retainedStandby string, readOnlyStreamStage bool) (cnpgObservation, error) {
	cluster, err := c.get(ctx, "cluster.postgresql.cnpg.io", selected.Namespace, selected.Name, false)
	if err != nil {
		return cnpgObservation{}, err
	}
	generation, validGeneration := value(cluster, "metadata", "generation").(float64)
	if text(cluster, "metadata", "namespace") != selected.Namespace || text(cluster, "metadata", "name") != selected.Name || !validGeneration || generation < 1 || generation > 2147483647 || generation != float64(int64(generation)) {
		return cnpgObservation{}, errors.New("database response is not bound to the selected current resource")
	}
	pods, err := c.list(ctx, "pods", selected.Namespace)
	if err != nil {
		return cnpgObservation{}, err
	}
	streamingCutover := c.cnpgStreamingCutover == selected && selected.Name != ""
	owned, err := healthyCNPGPodsForObservation(cluster, pods, retainedStandby, readOnlyStreamStage, streamingCutover)
	if err != nil {
		return cnpgObservation{}, err
	}
	return cnpgObservation{Cluster: cluster, Pods: owned, States: map[string]postgresState{}, retainedStandby: retainedStandby,
		readOnlyStreamStage: readOnlyStreamStage, streamingCutover: streamingCutover}, nil
}

// readCNPGPhysicalState captures the primary barrier before the standbys.
func (c client) readCNPGPhysicalState(ctx context.Context, observation *cnpgObservation) error {
	primary := text(observation.Cluster, "status", "currentPrimary")
	ordered := make([]object, 0, len(observation.Pods))
	for _, pod := range observation.Pods {
		if text(pod, "metadata", "name") == primary {
			ordered = append(ordered, pod)
		}
	}
	for _, pod := range observation.Pods {
		if text(pod, "metadata", "name") != primary {
			ordered = append(ordered, pod)
		}
	}
	if len(ordered) == 0 || text(ordered[0], "metadata", "name") != primary {
		return errors.New("complete physical database coverage is required")
	}
	for _, pod := range ordered {
		state, err := c.observePostgres(ctx, observation.Cluster, pod)
		if err != nil {
			return err
		}
		observation.States[text(pod, "metadata", "name")] = state
	}
	return nil
}
