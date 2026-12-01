package claude

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type mixedPoolAntigravityExecutor struct {
	issue7521ClaudeExecutor
}

func (*mixedPoolAntigravityExecutor) Identifier() string { return "antigravity" }

// A Claude-format route served by Claude and another provider must still give
// Claude clients a unified reset when the whole pool is exhausted, and that
// reset must be the pool's earliest recovery rather than the last attempt's.
func TestClaudeMixedProviderPool429ReportsEarliestUnifiedReset(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const model = "mixed-pool-claude-route-model"
	claudeHint := 3 * time.Hour
	otherHint := 95 * time.Minute

	claudeErr := func() error {
		staleReset := strconv.FormatInt(time.Now().Add(claudeHint).Unix(), 10)
		return &issue7521UpstreamError{
			status:     http.StatusTooManyRequests,
			body:       `{"type":"error","error":{"type":"rate_limit_error","message":"Claude account limited."}}`,
			retryAfter: claudeHint,
			headers: http.Header{
				"Retry-After":                                      {"10800"},
				"Anthropic-Ratelimit-Unified-Status":               {"rejected"},
				"Anthropic-Ratelimit-Unified-Reset":                {staleReset},
				"Anthropic-Ratelimit-Unified-Representative-Claim": {"seven_day"},
			},
		}
	}
	otherErr := func() error {
		return &issue7521UpstreamError{
			status:     http.StatusTooManyRequests,
			body:       `{"error":{"code":429,"message":"Resource has been exhausted.","status":"RESOURCE_EXHAUSTED"}}`,
			retryAfter: otherHint,
		}
	}
	newExecutor := func(errFn func() error) issue7521ClaudeExecutor {
		return issue7521ClaudeExecutor{
			executeFn: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
				return coreexecutor.Response{}, errFn()
			},
			streamFn: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
				chunks := make(chan coreexecutor.StreamChunk, 1)
				chunks <- coreexecutor.StreamChunk{Err: errFn()}
				close(chunks)
				return &coreexecutor.StreamResult{Chunks: chunks}, nil
			},
			countFn: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
				return coreexecutor.Response{}, errFn()
			},
		}
	}

	for _, tc := range []struct {
		name      string
		path      string
		streaming bool
	}{
		{name: "messages_non_stream", path: "/v1/messages", streaming: false},
		{name: "messages_stream", path: "/v1/messages", streaming: true},
		{name: "count_tokens", path: "/v1/messages/count_tokens", streaming: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claudeExec := newExecutor(claudeErr)
			manager := coreauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(&claudeExec)
			manager.RegisterExecutor(&mixedPoolAntigravityExecutor{issue7521ClaudeExecutor: newExecutor(otherErr)})

			reg := registry.GetGlobalRegistry()
			for _, provider := range []string{"claude", "antigravity"} {
				authID := "mixed-pool-" + tc.name + "-" + provider
				auth := &coreauth.Auth{
					ID:         authID,
					Provider:   provider,
					Status:     coreauth.StatusActive,
					Attributes: map[string]string{"api_key": "key-" + provider},
				}
				if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
					t.Fatalf("register auth: %v", errReg)
				}
				reg.RegisterClient(authID, provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() {
					reg.UnregisterClient(authID)
				})
			}

			handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, manager))
			router := gin.New()
			router.POST("/v1/messages", handler.ClaudeMessages)
			router.POST("/v1/messages/count_tokens", handler.ClaudeCountTokens)

			// The first request exhausts the pool; the second is rejected by the
			// local cooldown without reaching either upstream.
			for _, attempt := range []string{"exhausting", "cooldown"} {
				body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":` + strconv.FormatBool(tc.streaming) + `}`
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				before := time.Now().Unix()
				router.ServeHTTP(rec, req)
				after := time.Now().Unix()

				if rec.Code != http.StatusTooManyRequests {
					t.Fatalf("%s: status = %d, want 429; body=%s", attempt, rec.Code, rec.Body.String())
				}
				seconds, errParse := strconv.ParseInt(rec.Header().Get("Retry-After"), 10, 64)
				if errParse != nil || seconds <= 0 || seconds > int64((otherHint+10*time.Second).Seconds()) {
					t.Fatalf("%s: Retry-After = %q, want the earliest pool recovery near %d", attempt, rec.Header().Get("Retry-After"), int64(otherHint.Seconds()))
				}
				if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
					t.Fatalf("%s: Anthropic-Ratelimit-Unified-Status = %q, want rejected", attempt, got)
				}
				resetAt, errReset := strconv.ParseInt(rec.Header().Get("Anthropic-Ratelimit-Unified-Reset"), 10, 64)
				if errReset != nil || resetAt < before+seconds || resetAt > after+seconds {
					t.Fatalf("%s: Anthropic-Ratelimit-Unified-Reset = %q, want unix epoch in [%d, %d]", attempt, rec.Header().Get("Anthropic-Ratelimit-Unified-Reset"), before+seconds, after+seconds)
				}
				if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Representative-Claim"); got != "" {
					t.Fatalf("%s: Anthropic-Ratelimit-Unified-Representative-Claim = %q, want the Claude account's stale claim dropped", attempt, got)
				}
			}
		})
	}
}

// When Antigravity switches late to a thinking variant (for example
// claude-opus-5-5-high -> -medium) and cools only that variant while Claude is
// also rate limited, both the exhausting 429 and follow-up 429s must still emit
// the pool's earliest unified reset rather than falling back to Claude or nil.
func TestClaudeMixedProviderLateVariantPool429ReportsEarliestUnifiedReset(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		routeModel  = "mixed-pool-late-variant-opus"
		variantName = "mixed-pool-late-variant-opus-medium"
	)
	claudeHint := 3 * time.Hour
	agHint := 20 * time.Minute

	claudeErr := func() error {
		staleReset := strconv.FormatInt(time.Now().Add(claudeHint).Unix(), 10)
		return &issue7521UpstreamError{
			status:     http.StatusTooManyRequests,
			body:       `{"type":"error","error":{"type":"rate_limit_error","message":"Claude account limited."}}`,
			retryAfter: claudeHint,
			headers: http.Header{
				"Retry-After":                        {"10800"},
				"Anthropic-Ratelimit-Unified-Status": {"rejected"},
				"Anthropic-Ratelimit-Unified-Reset":  {staleReset},
			},
		}
	}

	agAttemptErr := func(ctx context.Context, auth *coreauth.Auth) error {
		if errCooldown := coreauth.CheckAntigravityTargetModel(ctx, auth, variantName, time.Now(), false); errCooldown != nil {
			return coreauth.RejectAntigravityTarget(errCooldown)
		}
		coreexecutor.SetUpstreamAttemptModel(ctx, variantName)
		return &issue7521UpstreamError{
			status:     http.StatusTooManyRequests,
			body:       `{"error":{"code":429,"message":"Resource has been exhausted.","status":"RESOURCE_EXHAUSTED"}}`,
			retryAfter: agHint,
		}
	}

	claudeExec := issue7521ClaudeExecutor{
		executeFn: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{}, claudeErr()
		},
	}
	agExec := &mixedPoolAntigravityExecutor{
		issue7521ClaudeExecutor: issue7521ClaudeExecutor{
			executeFn: func(ctx context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
				return coreexecutor.Response{}, agAttemptErr(ctx, auth)
			},
		},
	}

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&claudeExec)
	manager.RegisterExecutor(agExec)

	reg := registry.GetGlobalRegistry()
	for _, spec := range []struct {
		provider string
		priority string
	}{
		{provider: "antigravity", priority: "20"},
		{provider: "claude", priority: "0"},
	} {
		authID := "mixed-pool-late-variant-" + spec.provider
		auth := &coreauth.Auth{
			ID:         authID,
			Provider:   spec.provider,
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{"api_key": "key-" + spec.provider, "priority": spec.priority},
		}
		if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("register auth: %v", errReg)
		}
		reg.RegisterClient(authID, spec.provider, []*registry.ModelInfo{{ID: routeModel}})
		t.Cleanup(func() {
			reg.UnregisterClient(authID)
		})
	}

	handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, manager))
	router := gin.New()
	router.POST("/v1/messages", handler.ClaudeMessages)

	for _, attempt := range []string{"exhausting", "follow_up"} {
		body := `{"model":"` + routeModel + `","messages":[{"role":"user","content":"hi"}],"stream":false}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		before := time.Now().Unix()
		router.ServeHTTP(rec, req)
		after := time.Now().Unix()

		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("%s: status = %d, want 429; body=%s", attempt, rec.Code, rec.Body.String())
		}
		seconds, errParse := strconv.ParseInt(rec.Header().Get("Retry-After"), 10, 64)
		if errParse != nil || seconds <= 0 || seconds > int64((agHint+10*time.Second).Seconds()) {
			t.Fatalf("%s: Retry-After = %q, want earliest recovery near %d", attempt, rec.Header().Get("Retry-After"), int64(agHint.Seconds()))
		}
		if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
			t.Fatalf("%s: Anthropic-Ratelimit-Unified-Status = %q, want rejected", attempt, got)
		}
		resetAt, errReset := strconv.ParseInt(rec.Header().Get("Anthropic-Ratelimit-Unified-Reset"), 10, 64)
		if errReset != nil || resetAt < before+seconds || resetAt > after+seconds {
			t.Fatalf("%s: Anthropic-Ratelimit-Unified-Reset = %q, want unix epoch in [%d, %d]", attempt, rec.Header().Get("Anthropic-Ratelimit-Unified-Reset"), before+seconds, after+seconds)
		}
	}
}

// When another eligible credential recovers before failover finishes, raw
// upstream unified headers from the last attempted credential must not leak
// under passthrough headers and tell Claude clients to wait for hours.
func TestClaudeRecoveredPoolSuppressesStaleUpstreamUnifiedHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const model = "recovered-pool-claude-route-model"
	const agAuthID = "recovered-pool-antigravity"
	claudeHint := 3 * time.Hour

	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)

	agExec := &mixedPoolAntigravityExecutor{
		issue7521ClaudeExecutor: issue7521ClaudeExecutor{
			executeFn: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
				return coreexecutor.Response{}, &issue7521UpstreamError{
					status:     http.StatusTooManyRequests,
					body:       `{"error":{"code":429,"message":"Short limit"}}`,
					retryAfter: time.Minute,
				}
			},
		},
	}
	claudeExec := issue7521ClaudeExecutor{
		executeFn: func(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
			// Simulate the earlier-cooling Antigravity credential recovering
			// before the slow Claude failover attempt finishes.
			manager.MarkResult(ctx, coreauth.Result{
				AuthID:   agAuthID,
				Provider: "antigravity",
				Model:    model,
				Success:  true,
			})
			staleReset := strconv.FormatInt(time.Now().Add(claudeHint).Unix(), 10)
			return coreexecutor.Response{}, &issue7521UpstreamError{
				status:     http.StatusTooManyRequests,
				body:       `{"type":"error","error":{"type":"rate_limit_error","message":"Claude account limited."}}`,
				retryAfter: claudeHint,
				headers: http.Header{
					"Retry-After":                        {"10800"},
					"Anthropic-Ratelimit-Unified-Status": {"rejected"},
					"Anthropic-Ratelimit-Unified-Reset":  {staleReset},
					"X-Upstream-Trace":                   {"trace-b"},
				},
			}
		},
	}

	manager.RegisterExecutor(agExec)
	manager.RegisterExecutor(&claudeExec)

	reg := registry.GetGlobalRegistry()
	for _, spec := range []struct {
		id       string
		provider string
		priority string
	}{
		{id: agAuthID, provider: "antigravity", priority: "20"},
		{id: "recovered-pool-claude", provider: "claude", priority: "0"},
	} {
		auth := &coreauth.Auth{
			ID:         spec.id,
			Provider:   spec.provider,
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{"api_key": "key-" + spec.provider, "priority": spec.priority},
		}
		if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("register auth: %v", errReg)
		}
		reg.RegisterClient(spec.id, spec.provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() {
			reg.UnregisterClient(spec.id)
		})
	}

	handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, manager))
	router := gin.New()
	router.POST("/v1/messages", handler.ClaudeMessages)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Upstream-Trace"); got != "trace-b" {
		t.Fatalf("X-Upstream-Trace = %q, want trace-b preserved", got)
	}
	if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "" {
		t.Fatalf("Anthropic-Ratelimit-Unified-Status = %q, want suppressed when another credential recovered", got)
	}
	if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Reset"); got != "" {
		t.Fatalf("Anthropic-Ratelimit-Unified-Reset = %q, want suppressed when another credential recovered", got)
	}
}

// Antigravity 429 QUOTA_EXHAUSTED stops the request at the conductor boundary
// without failing over to other providers. When sibling credentials are already
// cooling, the terminal stop path must still compute the pool's earliest
// recovery so Claude clients get accurate Retry-After and unified reset headers
// on that exhausting response; when a sibling is healthy, unified headers stay
// absent.
func TestClaudeMixedProviderAntigravityQuotaStopReportsPoolReset(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		routeModel  = "mixed-pool-ag-quota-stop-opus"
		variantName = "mixed-pool-ag-quota-stop-opus-high"
	)
	const agQuotaBody = `{"error":{"code":429,"message":"Third-party quota reached. Resets in 59m.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"model":"mixed-pool-ag-quota-stop-opus-high"}}]}}`

	claudeCooldown := 15 * time.Minute
	agCooldown := 59 * time.Minute

	agErrFn := func(ctx context.Context) error {
		coreexecutor.SetUpstreamAttemptModel(ctx, variantName)
		return &issue7521UpstreamError{
			status:     http.StatusTooManyRequests,
			body:       agQuotaBody,
			retryAfter: agCooldown,
		}
	}

	for _, tc := range []struct {
		name          string
		path          string
		streaming     bool
		claudeCooling bool
	}{
		{name: "messages_non_stream_exhausted", path: "/v1/messages", streaming: false, claudeCooling: true},
		{name: "messages_stream_exhausted", path: "/v1/messages", streaming: true, claudeCooling: true},
		{name: "count_tokens_exhausted", path: "/v1/messages/count_tokens", streaming: false, claudeCooling: true},
		{name: "messages_non_stream_partial", path: "/v1/messages", streaming: false, claudeCooling: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := coreauth.NewManager(nil, nil, nil)
			agExec := &mixedPoolAntigravityExecutor{
				issue7521ClaudeExecutor: issue7521ClaudeExecutor{
					executeFn: func(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
						return coreexecutor.Response{}, agErrFn(ctx)
					},
					streamFn: func(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
						return nil, agErrFn(ctx)
					},
					countFn: func(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
						return coreexecutor.Response{}, agErrFn(ctx)
					},
				},
			}
			claudeExec := issue7521ClaudeExecutor{}
			manager.RegisterExecutor(agExec)
			manager.RegisterExecutor(&claudeExec)

			reg := registry.GetGlobalRegistry()
			claudeAuthID := "ag-quota-stop-claude-" + tc.name
			agAuthID := "ag-quota-stop-ag-" + tc.name
			for _, spec := range []struct {
				id       string
				provider string
				priority string
			}{
				{id: agAuthID, provider: "antigravity", priority: "10"},
				{id: claudeAuthID, provider: "claude", priority: "0"},
			} {
				auth := &coreauth.Auth{
					ID:         spec.id,
					Provider:   spec.provider,
					Status:     coreauth.StatusActive,
					Attributes: map[string]string{"api_key": "key-" + spec.provider, "priority": spec.priority},
				}
				if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
					t.Fatalf("register auth: %v", errReg)
				}
				reg.RegisterClient(spec.id, spec.provider, []*registry.ModelInfo{{ID: routeModel}})
				t.Cleanup(func() {
					reg.UnregisterClient(spec.id)
				})
			}

			if tc.claudeCooling {
				retryAfter := claudeCooldown
				manager.MarkResult(context.Background(), coreauth.Result{
					AuthID:     claudeAuthID,
					Provider:   "claude",
					Model:      routeModel,
					Success:    false,
					RetryAfter: &retryAfter,
					Error:      &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"},
				})
			}

			handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, manager))
			router := gin.New()
			router.POST("/v1/messages", handler.ClaudeMessages)
			router.POST("/v1/messages/count_tokens", handler.ClaudeCountTokens)

			body := `{"model":"` + routeModel + `","messages":[{"role":"user","content":"hi"}],"stream":` + strconv.FormatBool(tc.streaming) + `}`
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			before := time.Now().Unix()
			router.ServeHTTP(rec, req)
			after := time.Now().Unix()

			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429; body=%s", rec.Code, rec.Body.String())
			}
			if !tc.claudeCooling {
				if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "" {
					t.Fatalf("Anthropic-Ratelimit-Unified-Status = %q, want empty while Claude is healthy", got)
				}
				if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Reset"); got != "" {
					t.Fatalf("Anthropic-Ratelimit-Unified-Reset = %q, want empty while Claude is healthy", got)
				}
				return
			}
			seconds, errParse := strconv.ParseInt(rec.Header().Get("Retry-After"), 10, 64)
			if errParse != nil || seconds <= 0 || seconds > int64((claudeCooldown+10*time.Second).Seconds()) {
				t.Fatalf("Retry-After = %q, want earliest pool recovery near %d (not Antigravity's %d)", rec.Header().Get("Retry-After"), int64(claudeCooldown.Seconds()), int64(agCooldown.Seconds()))
			}
			if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
				t.Fatalf("Anthropic-Ratelimit-Unified-Status = %q, want rejected", got)
			}
			resetAt, errReset := strconv.ParseInt(rec.Header().Get("Anthropic-Ratelimit-Unified-Reset"), 10, 64)
			if errReset != nil || resetAt < before+seconds || resetAt > after+seconds {
				t.Fatalf("Anthropic-Ratelimit-Unified-Reset = %q, want unix epoch in [%d, %d]", rec.Header().Get("Anthropic-Ratelimit-Unified-Reset"), before+seconds, after+seconds)
			}
		})
	}
}
