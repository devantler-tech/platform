package main

import (
	"context"
	"crypto/sha256"
	"time"

	"github.com/devantler-tech/platform/kagent-runtime-services/internal/actorauth"
	"github.com/google/uuid"
	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"google.golang.org/grpc"
)

type scheduleReader interface {
	ListScheduledRunExecutions(context.Context, *apiv1.ListScheduledRunExecutionsRequest, ...grpc.CallOption) (*apiv1.ListScheduledRunExecutionsResponse, error)
}

type scheduleBinding struct {
	namespace, agent, agentUID, revision string
	owner, scheduleID                    string
	promptHash                           [32]byte
	scheduledFor                         time.Time
}

type gate struct {
	actors      actorauth.Resolver
	verifyActor actorauth.Verifier
	schedules   scheduleReader
	bindings    []scheduleBinding
}

type permit struct {
	ExecutionID string `json:"executionId"`
	SessionID   string `json:"sessionId"`
}

func validExecutionID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func (b scheduleBinding) permitsExecution(e *apiv1.ScheduledRunExecution, sessionID string, now time.Time) bool {
	if e.GetSessionId() != sessionID || e.GetScheduledRunId() != b.scheduleID || e.GetCreator() != b.owner ||
		e.GetState() != apiv1.ScheduledRunExecutionState_SCHEDULED_RUN_EXECUTION_STATE_RUNNING ||
		sha256.Sum256([]byte(e.GetPrompt())) != b.promptHash {
		return false
	}
	scheduled, deadline := e.GetScheduledTime(), e.GetDeadline()
	return scheduled != nil && scheduled.CheckValid() == nil && scheduled.AsTime().Equal(b.scheduledFor) &&
		!scheduled.AsTime().After(now) && deadline != nil && deadline.CheckValid() == nil && deadline.AsTime().After(now)
}
