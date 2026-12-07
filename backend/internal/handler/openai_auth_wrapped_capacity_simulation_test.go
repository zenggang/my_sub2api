//go:build unit && simulation

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// OAuth has a fixed Codex URL. Redirect only its address to the local simulation,
// retaining the real request builder, HTTP transport, response reader and handler.
type authWrappedCapacitySimulationUpstream struct {
	delegate service.HTTPUpstream
	base     *url.URL
}

func (u *authWrappedCapacitySimulationUpstream) redirect(req *http.Request) *http.Request {
	copy := req.Clone(req.Context())
	copy.URL.Scheme, copy.URL.Host = u.base.Scheme, u.base.Host
	copy.URL.Path = strings.TrimRight(u.base.Path, "/") + req.URL.Path
	copy.Host = u.base.Host
	return copy
}

func (u *authWrappedCapacitySimulationUpstream) Do(req *http.Request, _ string, id int64, concurrency int) (*http.Response, error) {
	return u.delegate.Do(u.redirect(req), "", id, concurrency)
}

func (u *authWrappedCapacitySimulationUpstream) DoWithTLS(req *http.Request, _ string, id int64, concurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	return u.delegate.DoWithTLS(u.redirect(req), "", id, concurrency, profile)
}

func TestOpenAIAuthWrappedCapacityPostmanSimulation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	base := strings.TrimRight(os.Getenv("TEST_OPENAI_AUTH_CAPACITY_SIMULATION_URL"), "/")
	require.NotEmpty(t, base, "start the openai-auth-wrapped-capacity Postman simulation first")
	baseURL, err := url.Parse(base)
	require.NoError(t, err)
	for _, passthrough := range []bool{false, true} {
		mode := "native"
		if passthrough {
			mode = "passthrough"
		}
		for _, scenario := range []string{"recover", "exhaust-switch", "exhaust-single", "genuine-auth"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				groupID := int64(24)
				repo := &grokCredentialHandlerRepo{}
				accountCount := 2
				if scenario == "exhaust-single" {
					accountCount = 1
				}
				for i := 0; i < accountCount; i++ {
					repo.accounts = append(repo.accounts, service.Account{
						ID: int64(801 + i), Name: fmt.Sprintf("fixture-%c", 'a'+i), Platform: service.PlatformOpenAI,
						Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, Concurrency: 1, Priority: i + 1,
						Credentials: map[string]any{
							"access_token": fmt.Sprintf("fixture-account-%c", 'a'+i), "refresh_token": "fixture-refresh",
							"chatgpt_account_id": fmt.Sprintf("fixture-%c", 'a'+i), "openai_passthrough": passthrough,
						},
					})
				}
				cfg := &config.Config{RunMode: config.RunModeSimple}
				cfg.Gateway.MaxAccountSwitches = 3
				billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
				t.Cleanup(billing.Stop)
				limits := service.NewRateLimitService(repo, nil, cfg, nil, nil)
				upstream := &authWrappedCapacitySimulationUpstream{delegate: repository.NewHTTPUpstream(cfg), base: baseURL}
				gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, &grokMediaSlotBindings{}, cfg, nil, nil,
					service.NewBillingService(cfg, nil), limits, billing, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
				gateway.SetAccountUserPauseService(newUnpausedAccountUserPauseService())
				cache := &concurrencyCacheMock{
					acquireUserSlotFn:    func(context.Context, int64, int, string) (bool, error) { return true, nil },
					acquireAccountSlotFn: func(context.Context, int64, int, string) (bool, error) { return true, nil },
				}
				h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(cache), billing, &service.APIKeyService{}, nil, nil, nil, nil, cfg)
				apiKey := &service.APIKey{ID: 902, GroupID: &groupID, User: &service.User{ID: 903, Status: service.StatusActive},
					Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive}}
				router := gin.New()
				router.Use(func(c *gin.Context) {
					c.Set(string(middleware.ContextKeyAPIKey), apiKey)
					c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 1})
					c.Next()
				})
				router.POST("/v1/responses", h.Responses)
				model := "gpt-6.1-sol-" + scenario + "-" + mode
				rec := httptest.NewRecorder()
				body := fmt.Sprintf(`{"model":%q,"instructions":"Reply briefly","input":[{"role":"user","content":"hello"}],"stream":true}`, model)
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				router.ServeHTTP(rec, req)

				res, err := http.Get(base + "/_requests")
				require.NoError(t, err)
				defer res.Body.Close()
				var all, hits []struct {
					Model, Account string
					Status         int
				}
				require.NoError(t, json.NewDecoder(res.Body).Decode(&all))
				for _, hit := range all {
					if hit.Model == model {
						hits = append(hits, hit)
					}
				}
				require.NotEmpty(t, hits, "the real HTTP transport must reach the simulation: status=%d body=%s", rec.Code, rec.Body.String())
				require.Equal(t, "a", hits[0].Account)
				require.Equal(t, 401, hits[0].Status)
				if scenario == "genuine-auth" {
					require.Equal(t, 200, rec.Code, rec.Body.String())
					require.Equal(t, []int64{801}, repo.setTempIDs, "genuine OAuth 401 keeps its existing cooldown")
					require.Len(t, hits, 2)
					require.Equal(t, "b", hits[1].Account)
					return
				}
				require.Empty(t, repo.setTempIDs)
				require.Empty(t, repo.setErrorIDs)
				require.Empty(t, repo.rateLimitedAccountIDs())
				for _, account := range repo.accounts {
					require.True(t, account.IsSchedulable())
				}
				if scenario == "exhaust-single" {
					require.Equal(t, 503, rec.Code, rec.Body.String())
					require.Greater(t, len(hits), 1)
					require.LessOrEqual(t, len(hits), 4, "retries remain bounded")
				} else {
					require.Equal(t, 200, rec.Code, rec.Body.String())
					require.Contains(t, rec.Body.String(), "Recovered")
					require.NotContains(t, rec.Body.String(), `"authentication_error"`)
					if scenario == "recover" {
						require.Len(t, hits, 2)
						require.Equal(t, "a", hits[1].Account)
					} else {
						require.Greater(t, len(hits), 2)
						require.Equal(t, "b", hits[len(hits)-1].Account)
					}
				}
			})
		}
	}
}
