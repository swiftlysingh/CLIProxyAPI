package auth

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestClaudeCooldownHeaders(t *testing.T) {
	hint := 95 * time.Minute
	upstream := headerCarryingError{headers: http.Header{"Anthropic-Ratelimit-Unified-Status": {"rejected"}}}

	for _, tc := range []struct {
		name         string
		err          error
		wantReset    bool
		wantSuppress bool
	}{
		{
			name:         "exhausted pool reports its earliest recovery",
			err:          &poolCooldownTerminalError{cause: upstream, deadline: time.Now().Add(hint)},
			wantReset:    true,
			wantSuppress: true,
		},
		{
			name:         "mixed-provider cooldown reports its earliest recovery",
			err:          newModelCooldownErrorForCandidates(issue7521PoolModel, "", hint, upstream, false, nil),
			wantReset:    true,
			wantSuppress: true,
		},
		{
			name:         "partial pool suppresses stale single-account unified headers",
			err:          suppressClaudeUnifiedHeaders(withTrustedRetryAfter(upstream, &hint)),
			wantSuppress: true,
		},
		{
			name:         "expired pool deadline suppresses stale unified headers",
			err:          &poolCooldownTerminalError{cause: upstream, deadline: time.Now().Add(-time.Second)},
			wantSuppress: true,
		},
		{
			name:         "home round exhausted with nil aggregate suppresses raw unified headers",
			err:          markHomeRetryRoundExhausted(upstream, nil, false),
			wantSuppress: true,
		},
		{
			name: "single attempt while another credential is usable",
			err:  withTrustedRetryAfter(upstream, &hint),
		},
		{
			// Mirrors the Antigravity variant cooldown in antigravity_attempt.go.
			name: "single credential model cooldown",
			err:  &trustedRetryAfterError{cause: newModelCooldownError(issue7521PoolModel, "antigravity", hint), deadline: time.Now().Add(hint)},
		},
		{
			name: "single credential model cooldown after model restore",
			err:  restoreModelCooldownErrorModel(newModelCooldownError("", "antigravity", hint), issue7521PoolModel),
		},
		{
			name: "plain upstream 429",
			err:  upstream,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retryAfter := SafeResponseHeaders(tc.err).Get("Retry-After")
			before := time.Now().Unix()
			headers, suppress := ClaudeCooldownHeaders(tc.err, retryAfter)
			after := time.Now().Unix()
			if suppress != tc.wantSuppress {
				t.Fatalf("suppress = %v, want %v", suppress, tc.wantSuppress)
			}
			if !tc.wantReset {
				if len(headers) != 0 {
					t.Fatalf("ClaudeCooldownHeaders() = %v, want none", headers)
				}
				return
			}
			if got := headers.Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
				t.Fatalf("Anthropic-Ratelimit-Unified-Status = %q, want rejected", got)
			}
			seconds, errSeconds := strconv.ParseInt(retryAfter, 10, 64)
			if errSeconds != nil {
				t.Fatalf("Retry-After: %v", errSeconds)
			}
			resetAt, errReset := strconv.ParseInt(headers.Get("Anthropic-Ratelimit-Unified-Reset"), 10, 64)
			if errReset != nil || resetAt < before+seconds || resetAt > after+seconds {
				t.Fatalf("Anthropic-Ratelimit-Unified-Reset = %q, want now + Retry-After (%d)", headers.Get("Anthropic-Ratelimit-Unified-Reset"), seconds)
			}
			if got := headers.Get("Anthropic-Ratelimit-Unified-Representative-Claim"); got != "" {
				t.Fatalf("Anthropic-Ratelimit-Unified-Representative-Claim = %q, want none for a pool deadline", got)
			}
		})
	}
}

func TestAnnotatePoolCooldownLateVariantAndPartialPool(t *testing.T) {
	now := time.Now()
	agVariant := issue7521PoolModel + "-medium"
	agRecover := now.Add(20 * time.Minute)
	claudeRecover := now.Add(3 * time.Hour)

	agAuth := newIssue7521Auth("late-variant-ag")
	agAuth.Provider = "antigravity"
	agAuth.ModelStates = map[string]*ModelState{
		agVariant: {
			Status:         StatusActive,
			Unavailable:    true,
			NextRetryAfter: agRecover,
			Quota:          QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: agRecover},
		},
	}
	claudeAuth := newIssue7521Auth("late-variant-claude")
	claudeAuth.ModelStates = map[string]*ModelState{
		issue7521PoolModel: {
			Status:         StatusActive,
			Unavailable:    true,
			NextRetryAfter: claudeRecover,
			Quota:          QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: claudeRecover},
		},
	}

	agExec := &customStreamMockExecutor{identifier: "antigravity"}
	claudeExec := &customStreamMockExecutor{identifier: "claude"}
	manager := newIssue7521Manager(t, nil, claudeExec, agAuth, claudeAuth)
	manager.RegisterExecutor(agExec)

	ctx := withAntigravityAttemptedModels(context.Background())
	recordAntigravityAttemptedModel(ctx, agAuth.ID, agVariant)

	t.Run("exhausting 429 sees cooled late variant and wraps with earliest deadline", func(t *testing.T) {
		lastErr := withTrustedRetryAfter(newIssue7521Upstream429("claude limited", 3*time.Hour), func() *time.Duration { d := 3 * time.Hour; return &d }())
		wrapped := manager.annotatePoolCooldownTerminalErrorAt(ctx, []string{"antigravity", "claude"}, issue7521PoolModel, cliproxyexecutor.Options{}, lastErr, time.Time{}, now)
		poolErr, ok := wrapped.(*poolCooldownTerminalError)
		if !ok || poolErr == nil {
			t.Fatalf("wrapped = %T, want *poolCooldownTerminalError", wrapped)
		}
		if !poolErr.deadline.Equal(agRecover) {
			t.Fatalf("deadline = %v, want %v", poolErr.deadline, agRecover)
		}
		headers, suppress := ClaudeCooldownHeaders(wrapped, SafeResponseHeaders(wrapped).Get("Retry-After"))
		if !suppress || headers.Get("Anthropic-Ratelimit-Unified-Status") != "rejected" {
			t.Fatalf("ClaudeCooldownHeaders() = (%v, %v), want unified reset", headers, suppress)
		}
	})

	t.Run("single-credential late-variant modelCooldownError promotes when sibling is also cooling", func(t *testing.T) {
		singleErr := RejectAntigravityTarget(&trustedRetryAfterError{
			cause:    newModelCooldownError(agVariant, "antigravity", agRecover.Sub(now)),
			deadline: agRecover,
		})
		wrapped := manager.annotatePoolCooldownTerminalErrorAt(ctx, []string{"antigravity", "claude"}, issue7521PoolModel, cliproxyexecutor.Options{}, singleErr, time.Time{}, now)
		poolErr, ok := wrapped.(*poolCooldownTerminalError)
		if !ok || poolErr == nil {
			t.Fatalf("wrapped = %T, want *poolCooldownTerminalError", wrapped)
		}
		if !poolErr.deadline.Equal(agRecover) {
			t.Fatalf("deadline = %v, want %v", poolErr.deadline, agRecover)
		}
	})

	t.Run("recovered sibling wraps as partialPoolRateLimitError instead of pool cooldown", func(t *testing.T) {
		freshCtx := context.Background() // no late-variant attempt recorded -> agAuth looks unblocked
		lastErr := headerCarryingError{headers: http.Header{"Anthropic-Ratelimit-Unified-Status": {"rejected"}}}
		wrapped := manager.annotatePoolCooldownTerminalErrorAt(freshCtx, []string{"antigravity", "claude"}, issue7521PoolModel, cliproxyexecutor.Options{}, lastErr, time.Time{}, now)
		if statusCodeFromError(wrapped) != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", statusCodeFromError(wrapped))
		}
		headers, suppress := ClaudeCooldownHeaders(wrapped, SafeResponseHeaders(wrapped).Get("Retry-After"))
		if len(headers) != 0 || !suppress {
			t.Fatalf("ClaudeCooldownHeaders() = (%v, %v), want (nil, true)", headers, suppress)
		}
	})
	t.Run("headerless partial pool preserves concrete auth error", func(t *testing.T) {
		lastErr := &Error{Code: "rate_limited", HTTPStatus: http.StatusTooManyRequests}
		got := manager.annotatePoolCooldownTerminalErrorAt(context.Background(), []string{"antigravity", "claude"}, issue7521PoolModel, cliproxyexecutor.Options{}, lastErr, time.Time{}, now)
		if got != lastErr {
			t.Fatalf("error = %T, want original *auth.Error", got)
		}
	})

}
