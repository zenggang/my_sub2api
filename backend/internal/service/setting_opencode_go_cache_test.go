package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenCodeGoCacheRuntimeDefaultsAndRefresh(t *testing.T) {
	ctx := context.Background()
	off := OpenCodeGoCacheSettings{Mode: "off"}
	require.Equal(t, off, (*SettingService)(nil).OpenCodeGoCacheRuntime(ctx))
	repo := &panelRateLimitSettingRepo{}
	svc := &SettingService{settingRepo: repo}
	require.Equal(t, off, svc.OpenCodeGoCacheRuntime(ctx))
	require.Equal(t, off, svc.OpenCodeGoCacheRuntime(ctx))
	require.Equal(t, 1, repo.getValueCalls)

	active := OpenCodeGoCacheSettings{Mode: "active", RolloutPercent: 100}
	require.NoError(t, svc.SetOpenCodeGoCacheSettings(ctx, active))
	require.Equal(t, active, svc.OpenCodeGoCacheRuntime(ctx))
	require.Equal(t, 1, repo.getValueCalls)
	require.Equal(t, active, (&SettingService{settingRepo: repo}).OpenCodeGoCacheRuntime(ctx))

	repo.getValueErr = errors.New("database unavailable")
	svc.openCodeGoCache.Store(&cachedOpenCodeGoCacheSettings{settings: active})
	require.Equal(t, off, svc.OpenCodeGoCacheRuntime(ctx))
	require.Equal(t, off, svc.OpenCodeGoCacheRuntime(ctx))
	require.Equal(t, 3, repo.getValueCalls)
	_, err := svc.GetOpenCodeGoCacheSettings(ctx)
	require.ErrorIs(t, err, repo.getValueErr)
}

func TestOpenCodeGoCacheInvalidStoredSettingsFailClosed(t *testing.T) {
	for _, raw := range []string{`{`, `{"mode":"unknown"}`, `{"mode":"active","rollout_percent":101}`} {
		repo := &panelRateLimitSettingRepo{values: map[string]string{SettingKeyOpenCodeGoCache: raw}}
		svc := &SettingService{settingRepo: repo}
		_, err := svc.GetOpenCodeGoCacheSettings(context.Background())
		require.Error(t, err)
		require.Equal(t, OpenCodeGoCacheSettings{Mode: "off"}, svc.OpenCodeGoCacheRuntime(context.Background()))
	}
}

type openCodeGoCacheDelayedRepo struct {
	*panelRateLimitSettingRepo
	beforeRead func(context.Context)
}

func (r *openCodeGoCacheDelayedRepo) GetValue(ctx context.Context, key string) (string, error) {
	value, err := r.panelRateLimitSettingRepo.GetValue(ctx, key)
	r.beforeRead(ctx)
	return value, err
}

func TestOpenCodeGoCacheRuntimeStaleReadCannotUndoDisable(t *testing.T) {
	ctx := context.Background()
	off := OpenCodeGoCacheSettings{Mode: "off"}
	repo := &openCodeGoCacheDelayedRepo{panelRateLimitSettingRepo: &panelRateLimitSettingRepo{
		values: map[string]string{SettingKeyOpenCodeGoCache: `{"mode":"active","rollout_percent":100}`},
	}}
	svc := &SettingService{settingRepo: repo}
	repo.beforeRead = func(dbCtx context.Context) {
		deadline, ok := dbCtx.Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), openCodeGoCacheDBTimeout)
		require.NoError(t, svc.SetOpenCodeGoCacheSettings(ctx, off))
	}
	require.Equal(t, off, svc.OpenCodeGoCacheRuntime(ctx))
	require.Equal(t, off, svc.OpenCodeGoCacheRuntime(ctx))
	require.Equal(t, 1, repo.getValueCalls)
}
