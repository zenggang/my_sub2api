package repository

import (
	"context"
	"database/sql"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type taskMeteringRepository struct{ db *sql.DB }

func NewTaskMeteringRepository(db *sql.DB) service.TaskMeteringRepository {
	return &taskMeteringRepository{db: db}
}

func (repo *taskMeteringRepository) Record(ctx context.Context, r service.TaskMeteringRequest) error {
	// A replay with the same facts is a no-op. Never replace an existing
	// association or clear a conflict, even when concurrent writes race.
	_, err := repo.db.ExecContext(ctx, `
		INSERT INTO public.task_metering_requests AS m
		    (scope, execution_epoch, branch_id, attempt_id, route, role, started_ms, api_key_id, request_id, state)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'recorded')
		ON CONFLICT (attempt_id) DO UPDATE SET state = 'conflict'
		WHERE m.state <> 'conflict' AND
		       (m.scope, m.execution_epoch, m.branch_id, m.route, m.role, m.started_ms, m.api_key_id, m.request_id)
		    IS DISTINCT FROM
		       (excluded.scope, excluded.execution_epoch, excluded.branch_id, excluded.route, excluded.role,
		        excluded.started_ms, excluded.api_key_id, excluded.request_id)`,
		r.Scope, r.ExecutionEpoch, r.BranchID, r.AttemptID, r.Route, r.Role, r.StartedMS, r.APIKeyID, r.RequestID)
	return err
}

func (repo *taskMeteringRepository) MarkNotBilled(ctx context.Context, r service.TaskMeteringRequest) error {
	_, err := repo.db.ExecContext(ctx, `
		UPDATE public.task_metering_requests SET state = 'not_billed'
		WHERE attempt_id = $1 AND request_id = $2 AND api_key_id = $3 AND state = 'recorded'`,
		r.AttemptID, r.RequestID, r.APIKeyID)
	return err
}
