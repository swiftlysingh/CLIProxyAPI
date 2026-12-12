package claude

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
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

// A hard Antigravity quota stop can move to Claude before sending a response.
// If the pool is exhausted, the late-switched variant still counts toward its reset.
func TestClaudeMixedProviderAntigravityQuotaStopReportsPoolReset(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const routeModel = "mixed-pool-ag-quota-stop-opus"
	const variantName = routeModel + "-high"
	const quotaBody = `{"error":{"code":429,"message":"Third-party quota reached. Resets in 59m.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"model":"` + variantName + `"}}]}}`
	const agCooldown = 59 * time.Minute
	const shortCooldown = 15 * time.Minute
	const longCooldown = 2 * time.Hour

	agError := func(status int, body string) *issue7521UpstreamError {
		return &issue7521UpstreamError{status: status, body: body, retryAfter: agCooldown}
	}

	for _, mode := range []struct {
		name, path           string
		streaming, bootstrap bool
	}{
		{name: "messages_non_stream", path: "/v1/messages"},
		{name: "messages_stream_direct", path: "/v1/messages", streaming: true},
		{name: "messages_stream_bootstrap", path: "/v1/messages", streaming: true, bootstrap: true},
		{name: "count_tokens", path: "/v1/messages/count_tokens"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range []struct {
				name                      string
				sibling, single, affinity bool
				claudeCooling, claude429  time.Duration
				denial                    *issue7521UpstreamError
				wantStatus                int
				wantReset                 time.Duration
				wantClaudeCalls           int
			}{
				{name: "healthy", wantStatus: 200, wantClaudeCalls: 1},
				{name: "healthy_sibling", sibling: true, wantStatus: 200, wantClaudeCalls: 1},
				{name: "antigravity_only", sibling: true, single: true, wantStatus: 200},
				{name: "cooling_claude_with_ready_sibling", sibling: true, claudeCooling: shortCooldown, wantStatus: 429},
				{name: "claude_cooling_shorter", claudeCooling: shortCooldown, wantStatus: 429, wantReset: shortCooldown},
				{name: "claude_cooling_longer", claudeCooling: longCooldown, wantStatus: 429, wantReset: agCooldown},
				{name: "claude_also_429", claude429: shortCooldown, wantClaudeCalls: 1, wantStatus: 429, wantReset: shortCooldown},
				{name: "forbidden", denial: agError(403, `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Forbidden"}}`), wantStatus: 403},
				{name: "billing", denial: agError(402, `{"error":{"code":402,"message":"Payment required"}}`), wantStatus: 402},
				{name: "unauthorized", denial: agError(401, `{"error":"invalid_grant","error_description":"Token has been revoked"}`), wantStatus: 401},
				{name: "bad_request_policy", denial: agError(400, `{"error":{"code":400,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`), wantStatus: 400},
				{name: "strict_denial_with_quota", denial: agError(429, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`), wantStatus: 429},
				{name: "affinity", sibling: true, affinity: true, wantStatus: 200, wantClaudeCalls: 1},
			} {
				if tc.affinity && mode.path == "/v1/messages/count_tokens" {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					var selector coreauth.Selector = &coreauth.FillFirstSelector{}
					if tc.affinity {
						affinity := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
							Fallback: selector,
							RebindOn: coreauth.SessionAffinityRebindOnQuota,
						})
						t.Cleanup(affinity.Stop)
						selector = affinity
					}
					manager := coreauth.NewManager(nil, selector, nil)
					manager.SetConfig(&sdkconfig.Config{QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true}})
					manager.SetRetryConfig(1, 0, 1)

					prefix := mode.name + "-" + tc.name
					agID, siblingID, claudeID := prefix+"-ag", prefix+"-ag-sibling", prefix+"-claude"
					reg := registry.GetGlobalRegistry()
					register := func(id, provider, priority string) {
						t.Helper()
						reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: routeModel}})
						t.Cleanup(func() { reg.UnregisterClient(id) })
						auth, err := manager.Register(t.Context(), &coreauth.Auth{
							ID: id, Provider: provider, Status: coreauth.StatusActive,
							Attributes: map[string]string{"priority": priority},
						})
						if err != nil {
							t.Fatal(err)
						}
						if provider == "antigravity" {
							coreauth.SetAntigravityCreditsHintForAuth(auth, coreauth.AntigravityCreditsHint{
								Known: true, Available: true, CreditAmount: 100, MinCreditAmount: 1, UpdatedAt: time.Now(),
							})
							t.Cleanup(func() { coreauth.SetAntigravityCreditsHintForAuth(auth, coreauth.AntigravityCreditsHint{}) })
						}
					}

					var calls []string
					creditsCalls := 0
					warmingUp := tc.affinity
					makeExecutor := func(provider string) issue7521ClaudeExecutor {
						run := func(ctx context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
							if coreauth.AntigravityCreditsRequested(ctx) {
								creditsCalls++
							}
							calls = append(calls, auth.ID)
							switch {
							case auth.ID == agID && !warmingUp:
								if tc.denial != nil {
									return coreexecutor.Response{}, tc.denial
								}
								coreexecutor.SetUpstreamAttemptModel(ctx, variantName)
								return coreexecutor.Response{}, agError(429, quotaBody)
							case auth.ID == claudeID && tc.claude429 > 0:
								return coreexecutor.Response{}, &issue7521UpstreamError{status: 429, body: "Claude rate limited", retryAfter: tc.claude429}
							}
							return coreexecutor.Response{Payload: []byte(`{"id":"` + provider + `","input_tokens":1}`)}, nil
						}
						return issue7521ClaudeExecutor{
							executeFn: run,
							countFn:   run,
							streamFn: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
								resp, err := run(ctx, auth, req, opts)
								if err != nil && !mode.bootstrap {
									return nil, err
								}
								chunks := make(chan coreexecutor.StreamChunk, 1)
								if err != nil {
									chunks <- coreexecutor.StreamChunk{Err: err}
								} else {
									chunks <- coreexecutor.StreamChunk{Payload: []byte("data: " + string(resp.Payload) + "\n\n")}
								}
								close(chunks)
								return &coreexecutor.StreamResult{Chunks: chunks}, nil
							},
						}
					}
					manager.RegisterExecutor(&mixedPoolAntigravityExecutor{makeExecutor("antigravity")})
					claudeExec := makeExecutor("claude")
					manager.RegisterExecutor(&claudeExec)
					register(agID, "antigravity", "20")
					if tc.sibling {
						register(siblingID, "antigravity", "10")
					}
					if !tc.single {
						register(claudeID, "claude", "0")
					}
					if tc.claudeCooling > 0 {
						manager.MarkResult(t.Context(), coreauth.Result{
							AuthID: claudeID, Provider: "claude", Model: routeModel, RetryAfter: &tc.claudeCooling,
							Error: &coreauth.Error{HTTPStatus: 429, Message: "rate limited"},
						})
					}

					handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
						Streaming: sdkconfig.StreamingConfig{BootstrapRetries: 2},
					}, manager))
					router := gin.New()
					router.POST("/v1/messages", handler.ClaudeMessages)
					router.POST("/v1/messages/count_tokens", handler.ClaudeCountTokens)
					probe := func() *httptest.ResponseRecorder {
						body := `{"model":"` + routeModel + `","messages":[{"role":"user","content":"hi"}],"stream":` + strconv.FormatBool(mode.streaming) + `}`
						req := httptest.NewRequest(http.MethodPost, mode.path, strings.NewReader(body))
						req.Header.Set("Content-Type", "application/json")
						if tc.affinity {
							req.Header.Set("X-Session-Affinity", prefix)
						}
						rec := httptest.NewRecorder()
						router.ServeHTTP(rec, req)
						return rec
					}

					if tc.affinity {
						if rec := probe(); rec.Code != 200 || !slices.Equal(calls, []string{agID}) {
							t.Fatalf("warmup HTTP %d, calls %v, want Antigravity success", rec.Code, calls)
						}
						warmingUp = false
						calls = nil
					}
					before := time.Now().Unix()
					rec := probe()
					after := time.Now().Unix()
					if rec.Code != tc.wantStatus {
						t.Fatalf("HTTP %d, want %d, calls %v, body %s", rec.Code, tc.wantStatus, calls, rec.Body)
					}
					wantCalls := []string{agID}
					if tc.single {
						wantCalls = append(wantCalls, siblingID)
					}
					if tc.wantClaudeCalls > 0 {
						wantCalls = append(wantCalls, claudeID)
					}
					if !slices.Equal(calls, wantCalls) || creditsCalls != 0 {
						t.Fatalf("calls %v, want %v, paid calls %d, want 0", calls, wantCalls, creditsCalls)
					}
					if tc.wantClaudeCalls > 0 && tc.wantStatus == 200 && !strings.Contains(rec.Body.String(), `"id":"claude"`) {
						t.Fatalf("Claude response missing from %s", rec.Body)
					}
					if tc.wantReset > 0 {
						seconds, err := strconv.ParseInt(rec.Header().Get("Retry-After"), 10, 64)
						want := int64(tc.wantReset.Seconds())
						if err != nil || seconds < want-5 || seconds > want+5 {
							t.Fatalf("Retry-After = %q, want about %d", rec.Header().Get("Retry-After"), want)
						}
						if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
							t.Fatalf("unified status = %q, want rejected", got)
						}
						reset, err := strconv.ParseInt(rec.Header().Get("Anthropic-Ratelimit-Unified-Reset"), 10, 64)
						if err != nil || reset < before+seconds || reset > after+seconds {
							t.Fatalf("unified reset = %q, want unix epoch in [%d, %d]", rec.Header().Get("Anthropic-Ratelimit-Unified-Reset"), before+seconds, after+seconds)
						}
					}
					if tc.affinity {
						calls = nil
						if rec := probe(); rec.Code != 200 || !slices.Equal(calls, []string{claudeID}) {
							t.Fatalf("next request HTTP %d, calls %v, want only Claude", rec.Code, calls)
						}
					}
				})
			}
		})
	}
}

func TestClaudeMixedProviderAntigravityQuotaSurvivesHandlerBootstrapRetry(t *testing.T) {
	testClaudeMixedProviderAntigravityQuotaHandlerBootstrapRetry(t, false)
}

func TestClaudeMixedProviderAntigravityInBandQuotaSurvivesHandlerBootstrapRetry(t *testing.T) {
	testClaudeMixedProviderAntigravityQuotaHandlerBootstrapRetry(t, true)
}

func testClaudeMixedProviderAntigravityQuotaHandlerBootstrapRetry(t *testing.T, inBand bool) {
	t.Helper()
	const model = "mixed-pool-ag-bootstrap-retry"
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 1)

	var calls []string
	makeExecutor := func() issue7521ClaudeExecutor {
		return issue7521ClaudeExecutor{
			streamFn: func(_ context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
				calls = append(calls, auth.ID)
				chunks := make(chan coreexecutor.StreamChunk, 2)
				switch {
				case auth.ID == "bootstrap-ag":
					errQuota := &issue7521UpstreamError{
						status:     http.StatusTooManyRequests,
						body:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
						retryAfter: time.Hour,
					}
					if !inBand {
						return nil, errQuota
					}
					// The incomplete SSE event reaches the manager but yields no handler output.
					chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\",")}
					chunks <- coreexecutor.StreamChunk{Err: errQuota}
				case auth.ID == "bootstrap-claude" && !inBand:
					// The manager has a payload, but the handler buffers the incomplete SSE event.
					chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\",")}
					chunks <- coreexecutor.StreamChunk{Err: &coreauth.Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"}}
				default:
					chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\"}\n\n")}
				}
				close(chunks)
				return &coreexecutor.StreamResult{Chunks: chunks}, nil
			},
		}
	}
	manager.RegisterExecutor(&mixedPoolAntigravityExecutor{makeExecutor()})
	claudeExec := makeExecutor()
	manager.RegisterExecutor(&claudeExec)
	for _, credential := range []struct{ id, provider, priority string }{
		{"bootstrap-ag", "antigravity", "30"},
		{"bootstrap-ag-sibling", "antigravity", "20"},
		{"bootstrap-claude", "claude", "10"},
		{"bootstrap-claude-sibling", "claude", "0"},
	} {
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(credential.id, credential.provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(credential.id) })
		if _, err := manager.Register(t.Context(), &coreauth.Auth{
			ID: credential.id, Provider: credential.provider, Status: coreauth.StatusActive,
			Attributes: map[string]string{"priority": credential.priority},
		}); err != nil {
			t.Fatal(err)
		}
	}
	handler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		Streaming: sdkconfig.StreamingConfig{BootstrapRetries: 1},
	}, manager)
	probe := func() {
		t.Helper()
		data, _, errs := handler.ExecuteStreamWithAuthManager(t.Context(), "openai-response", model, []byte(`{"model":"`+model+`","stream":true}`), "")
		if data != nil {
			for range data {
			}
		}
		for msg := range errs {
			if msg != nil {
				t.Fatalf("stream error: %v, calls %v", msg.Error, calls)
			}
		}
	}

	probe()
	want := []string{"bootstrap-ag", "bootstrap-claude"}
	if !inBand {
		want = append(want, "bootstrap-claude-sibling")
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	calls = nil
	probe()
	if !slices.Equal(calls, []string{"bootstrap-ag-sibling"}) {
		t.Fatalf("new request calls = %v, want Antigravity sibling", calls)
	}
}
