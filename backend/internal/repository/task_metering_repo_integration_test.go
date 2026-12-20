//go:build integration

package repository

import (
	"context"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestTaskMeteringRepositoryPreservesOriginalBinding(t *testing.T) {
	repo := NewTaskMeteringRepository(integrationDB)
	ctx := context.Background()
	r := service.TaskMeteringRequest{Scope: strings.Repeat("c", 64), ExecutionEpoch: 2,
		BranchID: uuid.NewString(), AttemptID: uuid.NewString(), Route: "fallback", Role: "specialist",
		StartedMS: 1797727548000, APIKeyID: 12, RequestID: "client:" + uuid.NewString()}
	t.Cleanup(func() {
		_, err := integrationDB.Exec("DELETE FROM public.task_metering_requests WHERE attempt_id=$1", r.AttemptID)
		require.NoError(t, err)
	})
	assertBinding := func(want string) {
		t.Helper()
		var got service.TaskMeteringRequest
		var state string
		require.NoError(t, integrationDB.QueryRowContext(ctx, `
			SELECT scope, execution_epoch, branch_id, attempt_id, route, role, started_ms, api_key_id, request_id, state
			FROM public.task_metering_requests WHERE attempt_id=$1`, r.AttemptID).
			Scan(&got.Scope, &got.ExecutionEpoch, &got.BranchID, &got.AttemptID, &got.Route, &got.Role,
				&got.StartedMS, &got.APIKeyID, &got.RequestID, &state))
		require.Equal(t, r, got)
		require.Equal(t, want, state)
	}
	require.NoError(t, repo.Record(ctx, r))
	require.NoError(t, repo.Record(ctx, r))
	assertBinding("recorded")
	other := r
	other.RequestID = "client:" + uuid.NewString()
	require.NoError(t, repo.MarkNotBilled(ctx, other))
	assertBinding("recorded")
	require.NoError(t, repo.MarkNotBilled(ctx, r))
	require.NoError(t, repo.Record(ctx, r))
	assertBinding("not_billed")
	require.NoError(t, repo.Record(ctx, other))
	assertBinding("conflict")
	require.NoError(t, repo.MarkNotBilled(ctx, r))
	require.NoError(t, repo.Record(ctx, r))
	assertBinding("conflict")
}
