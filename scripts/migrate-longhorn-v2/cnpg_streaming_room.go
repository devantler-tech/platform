package main

import (
	"context"
	"errors"
	"strconv"
)

var errCNPGStreamingRoom = errors.New("the chosen server has no room to schedule the database copy")

// verifyCNPGStreamingRoom refuses a server on which a Pod of this run could not be
// scheduled. The Pods are pinned to it and run one after the other, so nothing else
// would make room: the run would wait in vain and leave its assets behind.
func verifyCNPGStreamingRoom(ctx context.Context, c client, node string, planned ...object) error {
	pods, err := c.list(ctx, "pods", "*")
	if err != nil {
		return err
	}
	live, err := c.get(ctx, "node", "", node, false)
	if err != nil {
		return err
	}
	if text(live, "metadata", "name") != node || len(pods) == 0 {
		return errCNPGStreamingRoom
	}
	memory, memoryErr := memoryBytes(text(live, "status", "allocatable", "memory"))
	cpu, cpuErr := runtimeMilliCPU(text(live, "status", "allocatable", "cpu"))
	slots, slotErr := strconv.Atoi(text(live, "status", "allocatable", "pods"))
	if err := errors.Join(memoryErr, cpuErr, slotErr); err != nil {
		return errors.Join(err, errCNPGStreamingRoom)
	}
	for _, pod := range pods {
		phase := text(pod, "status", "phase")
		if text(pod, "spec", "nodeName") != node || phase == "Succeeded" || phase == "Failed" {
			continue
		}
		usedMemory, memoryErr := podMemoryRequest(pod)
		usedCPU, cpuErr := runtimePodCPURequestUpper(pod)
		if err := errors.Join(memoryErr, cpuErr); err != nil {
			return errors.Join(err, errCNPGStreamingRoom)
		}
		memory, cpu, slots = memory-usedMemory, cpu-usedCPU, slots-1
	}
	for _, pod := range planned {
		needMemory, memoryErr := podMemoryRequest(pod)
		needCPU, cpuErr := runtimePodCPURequestUpper(pod)
		if err := errors.Join(memoryErr, cpuErr); err != nil {
			return errors.Join(err, errCNPGStreamingRoom)
		}
		if needMemory > memory || needCPU > cpu || slots < 1 {
			return errCNPGStreamingRoom
		}
	}
	return nil
}
