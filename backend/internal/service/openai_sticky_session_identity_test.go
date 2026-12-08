//go:build unit

package service

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestGenerateOpenAISessionHashPreservesStickyIdentity(t *testing.T) {
	const sessionID = "22222222-2222-4222-8222-222222222222"
	for _, tc := range []struct {
		name      string
		header    string
		body      string
		supported bool
	}{
		{"uuid_header", sessionID, `{"model":"gpt-6.2-astra","input":"hello"}`, true},
		{"non_uuid_header", "opencode-session", `{"input":"hello"}`, false},
		{"body_uuid", "", `{"prompt_cache_key":"22222222-2222-4222-8222-222222222222","input":"hello"}`, false},
		{"wrapped_body", "", `{"type":"response.create","response":{"prompt_cache_key":"wrapped-session","input":"hello"}}`, false},
		{"content_fallback", "", `{"model":"gpt-6.2-astra","instructions":"help","input":[{"role":"user","content":"hello"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
			if tc.header != "" {
				c.Request.Header.Set("session_id", tc.header)
			}
			PrepareOpenAIStickyRequest(c, "http")
			body := []byte(tc.body)
			seed := explicitOpenAIRequestSessionID(c, body)
			if seed == "" {
				seed = deriveOpenAIContentSessionSeed(body)
			}
			wantHash, wantLegacy := deriveOpenAISessionHashes(seed)

			gotHash := (&OpenAIGatewayService{}).GenerateSessionHash(c, body)

			require.Equal(t, wantHash, gotHash)
			md := stickyRequestMetadata(c.Request.Context())
			require.NotNil(t, md)
			require.Equal(t, gotHash, md.Hash)
			require.Equal(t, wantLegacy, md.Fingerprint)
			require.Equal(t, wantLegacy, md.LegacyHash)
			require.Equal(t, tc.supported, md.Supported)
			require.Equal(t, "http", md.Protocol)
		})
	}
}
