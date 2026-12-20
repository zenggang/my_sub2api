package service

import "context"

// TaskMeteringRequest binds an authenticated attempt to the gateway's own
// request ID. This evidence is independent of both charging and usage logging.
type TaskMeteringRequest struct {
	Scope, BranchID, AttemptID, Route, Role string
	ExecutionEpoch, StartedMS, APIKeyID     int64
	RequestID                               string
}

type TaskMeteringRepository interface {
	Record(ctx context.Context, request TaskMeteringRequest) error
	MarkNotBilled(ctx context.Context, request TaskMeteringRequest) error
}
