package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const (
	SettingKeyOpenCodeGoCache = "opencode_go_cache"
	OpenCodeGoCacheModeOff    = "off"
	OpenCodeGoCacheModeShadow = "shadow"
	OpenCodeGoCacheModeActive = "active"

	openCodeGoCacheTTL       = 5 * time.Second
	openCodeGoCacheDBTimeout = 250 * time.Millisecond
)

type OpenCodeGoCacheSettings struct {
	Mode           string `json:"mode"`
	RolloutPercent int    `json:"rollout_percent"`
}

type cachedOpenCodeGoCacheSettings struct {
	settings  OpenCodeGoCacheSettings
	expiresAt time.Time
}

func (cfg OpenCodeGoCacheSettings) validate() error {
	switch cfg.Mode {
	case OpenCodeGoCacheModeOff, OpenCodeGoCacheModeShadow, OpenCodeGoCacheModeActive:
	default:
		return errors.New("mode must be off, shadow or active")
	}
	if cfg.RolloutPercent < 0 || cfg.RolloutPercent > 100 {
		return errors.New("rollout_percent must be between 0 and 100")
	}
	return nil
}

// 管理接口直读持久化设置。配置损坏时显式返回错误，避免把运行时降级误报为已关闭。
func (s *SettingService) GetOpenCodeGoCacheSettings(ctx context.Context) (OpenCodeGoCacheSettings, error) {
	off := OpenCodeGoCacheSettings{Mode: OpenCodeGoCacheModeOff}
	raw, err := s.settingRepo.GetValue(ctx, SettingKeyOpenCodeGoCache)
	if errors.Is(err, ErrSettingNotFound) || (err == nil && strings.TrimSpace(raw) == "") {
		return off, nil
	}
	if err != nil {
		return off, fmt.Errorf("get OpenCode Go cache settings: %w", err)
	}
	var cfg OpenCodeGoCacheSettings
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return off, fmt.Errorf("decode OpenCode Go cache settings: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return off, fmt.Errorf("invalid stored OpenCode Go cache settings: %w", err)
	}
	return cfg, nil
}

func (s *SettingService) SetOpenCodeGoCacheSettings(ctx context.Context, cfg OpenCodeGoCacheSettings) error {
	if err := cfg.validate(); err != nil {
		return infraerrors.BadRequest("INVALID_OPENCODE_GO_CACHE", err.Error())
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := s.settingRepo.Set(ctx, SettingKeyOpenCodeGoCache, string(data)); err != nil {
		return fmt.Errorf("save OpenCode Go cache settings: %w", err)
	}
	s.openCodeGoCache.Store(&cachedOpenCodeGoCacheSettings{cfg, time.Now().Add(openCodeGoCacheTTL)})
	return nil
}

func (s *SettingService) OpenCodeGoCacheRuntime(ctx context.Context) OpenCodeGoCacheSettings {
	off := OpenCodeGoCacheSettings{Mode: OpenCodeGoCacheModeOff}
	if s == nil || s.settingRepo == nil {
		return off
	}
	if cached := s.openCodeGoCache.Load(); cached != nil && time.Now().Before(cached.expiresAt) {
		return cached.settings
	}

	s.openCodeGoCacheSF.Do(SettingKeyOpenCodeGoCache, func() (any, error) {
		prior := s.openCodeGoCache.Load()
		if prior != nil && time.Now().Before(prior.expiresAt) {
			return nil, nil
		}
		// 共享查询不受单个客户端断开影响。失败时只短暂缓存 off，不延用过期的 active。
		dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openCodeGoCacheDBTimeout)
		defer cancel()
		cfg, err := s.GetOpenCodeGoCacheSettings(dbCtx)
		if err != nil {
			slog.Warn("opencode_go_cache.settings_read_failed", "error", err)
			cfg = off
		}
		// 管理员在查询期间关闭实验时，过期查询不能把开关改回去。
		s.openCodeGoCache.CompareAndSwap(prior, &cachedOpenCodeGoCacheSettings{cfg, time.Now().Add(openCodeGoCacheTTL)})
		return nil, nil
	})
	return s.openCodeGoCache.Load().settings
}
