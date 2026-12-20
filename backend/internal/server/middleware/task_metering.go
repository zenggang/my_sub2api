package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	taskMeteringHeader   = "X-Task-Metering"
	taskMeteringContext  = "internal_task_metering"
	meteringWriteTimeout = 100 * time.Millisecond
)

var (
	meteringSecret      = regexp.MustCompile(`^[!-~]{32,}$`)
	meteringDigest      = regexp.MustCompile(`^[a-f0-9]{64}$`)
	meteringServerID    = regexp.MustCompile(`^[!-~]{1,64}$`)
	lastMeteringWarning atomic.Int64
)

type meteringBinding struct {
	repo    service.TaskMeteringRepository
	request service.TaskMeteringRequest
}

func meteringUUID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id.String() == s
}

func meteringNumber(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != s {
		return 0
	}
	return n
}

func verifyTaskMetering(header string, key []byte, now int64) (service.TaskMeteringRequest, bool) {
	var empty service.TaskMeteringRequest
	if len(header) > 384 {
		return empty, false
	}
	split := strings.LastIndexByte(header, '.')
	if split < 0 || !meteringDigest.MatchString(header[split+1:]) {
		return empty, false
	}
	message, signature := header[:split], header[split+1:]
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(message))
	if !hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(signature)) {
		return empty, false
	}

	f := strings.Split(message, ".")
	if len(f) != 10 || f[0] != "v1" {
		return empty, false
	}
	issued, apiKey, epoch, started := meteringNumber(f[1]), meteringNumber(f[2]), meteringNumber(f[4]), meteringNumber(f[9])
	if issued < now-300 || issued > now+300 || apiKey == 0 || epoch == 0 || len(f[9]) != 13 || started == 0 ||
		!meteringDigest.MatchString(f[3]) || !meteringUUID(f[5]) || !meteringUUID(f[6]) ||
		(f[7] != "primary" && f[7] != "fallback") || (f[8] != "main" && f[8] != "specialist") {
		return empty, false
	}
	return service.TaskMeteringRequest{
		APIKeyID: apiKey, Scope: f[3], ExecutionEpoch: epoch, BranchID: f[5],
		AttemptID: f[6], Route: f[7], Role: f[8], StartedMS: started,
	}, true
}

// TaskMeteringIngress always consumes the private header before request logging,
// authentication or proxying. It neither authenticates the user nor sets a billing ID.
func TaskMeteringIngress(repo service.TaskMeteringRepository, secret string) gin.HandlerFunc {
	enabled := repo != nil && meteringSecret.MatchString(secret)
	if secret != "" && !enabled {
		slog.Warn("Internal task metering disabled due to invalid configuration")
	}
	key := []byte(secret)
	return func(c *gin.Context) {
		header := c.Request.Header.Values(taskMeteringHeader)
		c.Request.Header.Del(taskMeteringHeader)
		if enabled && len(header) == 1 && c.Request.Method == http.MethodPost {
			switch strings.TrimSuffix(c.Request.URL.Path, "/") {
			case "/responses", "/v1/responses", "/backend-api/codex/responses",
				"/responses/compact", "/v1/responses/compact", "/backend-api/codex/responses/compact":
				if request, ok := verifyTaskMetering(header[0], key, time.Now().Unix()); ok {
					c.Set(taskMeteringContext, &meteringBinding{repo: repo, request: request})
				}
			}
		}
		c.Next()
	}
}

func (m *meteringBinding) write(fn func(context.Context, service.TaskMeteringRequest) error) bool {
	// A disconnected client may already have incurred usage. Keep the write
	// independent of cancellation, but never hold up dispatch on a stuck database.
	ctx, cancel := context.WithTimeout(context.Background(), meteringWriteTimeout)
	defer cancel()
	if err := fn(ctx, m.request); err != nil {
		now, last := time.Now().Unix(), lastMeteringWarning.Load()
		if now-last >= 60 && lastMeteringWarning.CompareAndSwap(last, now) {
			slog.Warn("Internal task metering write failed")
		}
		return false
	}
	return true
}

// RecordTaskMetering runs immediately after API key authentication. Never infer
// non-billing from an HTTP status, a closed connection or a missing usage row.
func RecordTaskMetering(c *gin.Context) {
	value, _ := c.Get(taskMeteringContext)
	m, ok := value.(*meteringBinding)
	if !ok {
		c.Next()
		return
	}
	apiKey, authenticated := GetAPIKeyFromContext(c)
	id, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string)
	if !authenticated || apiKey == nil || apiKey.ID != m.request.APIKeyID || !meteringServerID.MatchString(id) {
		c.Next()
		return
	}
	m.request.RequestID = "client:" + id
	recorded := m.write(m.repo.Record)
	c.Next()
	// These explicit admission decisions occur before model dispatch.
	if recorded && c.IsAborted() {
		reason, _ := GetIngressRejectReason(c)
		switch reason {
		case IngressRejectModelNotAllowed, IngressRejectConflictingRequestFields, IngressRejectGroupUnassigned:
			m.write(m.repo.MarkNotBilled)
		}
	}
}

// MatchesTaskMetering reports whether this signed Responses POST passed API
// key binding. RequestID is only populated after authentication, even when the
// optional correlation write fails and the caller has to use response headers.
func MatchesTaskMetering(c *gin.Context, apiKeyID int64, clientRequestID string) bool {
	value, _ := c.Get(taskMeteringContext)
	m, ok := value.(*meteringBinding)
	return ok && m.request.APIKeyID == apiKeyID && m.request.RequestID == "client:"+clientRequestID
}
