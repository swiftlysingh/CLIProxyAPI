package auth

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// An empty limit marks a cooldown whose provider evidence is insufficient or
// whose deadline covers overlapping limits. Nil denotes an older record.
type codexQuotaLimit struct {
	Plan          string `json:"plan,omitempty"`
	MeteredLimit  string `json:"metered_limit,omitempty"`
	WindowMinutes int64  `json:"window_minutes,omitempty"`
	Legacy        bool   `json:"legacy,omitempty"`
}

func (l *codexQuotaLimit) clone() *codexQuotaLimit {
	if l == nil {
		return nil
	}
	copyLimit := *l
	return &copyLimit
}

func equalCodexQuotaLimit(a, b *codexQuotaLimit) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func restoredCodexQuotaLimit(auth *Auth, record CooldownStateRecord, now time.Time) *codexQuotaLimit {
	if !strings.EqualFold(auth.Provider, "codex") || record.Quota.Reason != "credential_quota" {
		return nil
	}
	if record.CodexLimit != nil {
		return record.CodexLimit.clone()
	}
	if record.CredentialRetryAfter.After(now) || record.CredQuotaForceCooldownUntil.After(now) {
		return &codexQuotaLimit{}
	}
	if record.UsageLimitReachedEvaluated {
		return &codexQuotaLimit{Legacy: record.UsageLimitReached}
	}
	return nil
}

func recordCodexQuotaLimit(auth *Auth, failure *Error, headers http.Header, now time.Time) {
	rejection := codexUsageLimitError(failure)
	limit := &codexQuotaLimit{
		Plan:          rejection.Get("plan_type").String(),
		MeteredLimit:  normalizeCodexLimit(headers.Get("X-Codex-Active-Limit")),
		WindowMinutes: rejection.Get("limit_window_minutes").Int(),
	}
	kind := headers.Get("X-Codex-Rate-Limit-Reached-Type")
	overlaps := auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) &&
		!equalCodexQuotaLimit(auth.Quota.codexLimit, limit)
	if overlaps || (kind != "" && kind != "rate_limit_reached") {
		limit = &codexQuotaLimit{}
	}
	auth.Quota.codexLimit = limit
}

func codexUsageLimitError(failure *Error) ojson.Result {
	if failure == nil || failure.HTTPStatus != http.StatusTooManyRequests ||
		(failure.Code != "" && failure.Code != "usage_limit_reached") {
		return ojson.Result{}
	}
	root := ojson.Parse(failure.Message)
	for _, item := range []ojson.Result{root.Get("error"), root.Get("body.error"), root} {
		if code := item.Get("code").String(); item.Get("type").String() == "usage_limit_reached" &&
			(code == "" || code == "usage_limit_reached") {
			return item
		}
	}
	return ojson.Result{}
}

func normalizeCodexLimit(name string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "-", "_")
}

// ReconcileCodexQuota uses a fresh, account-bound Codex usage response to
// release the credential quota layer. The caller authenticates the upstream
// response and passes the credential snapshot used to send that request.
func (m *Manager) ReconcileCodexQuota(ctx context.Context, checked *Auth, body []byte, observedAt time.Time) {
	if m == nil || checked == nil || !ojson.ValidBytes(body) {
		return
	}
	releaseMutation, errLock := m.lockAuthMutationContext(ctx, checked.ID)
	if errLock != nil {
		return
	}

	now := time.Now()
	m.mu.Lock()
	auth := m.auths[checked.ID]
	if auth == nil || !strings.EqualFold(auth.Provider, "codex") || auth.Disabled || auth.Status == StatusDisabled ||
		auth.RequiresSignIn || hasUnauthorizedAuthFailure(auth) ||
		auth.RegistrationEpoch != checked.RegistrationEpoch || auth.CredentialVersion != checked.CredentialVersion ||
		auth.Generation != checked.Generation || !observedAt.After(auth.UpdatedAt) ||
		!auth.Quota.Exceeded || auth.Quota.Reason != "credential_quota" || !auth.Quota.NextRecoverAt.After(now) ||
		!auth.NextRetryAfter.Equal(auth.Quota.NextRecoverAt) || !codexUsageAvailable(auth, ojson.ParseBytes(body), observedAt) {
		m.mu.Unlock()
		releaseMutation()
		return
	}

	applyCooldownFields(&auth.Quota, QuotaState{})
	auth.NextRetryAfter = time.Time{}
	auth.cooldownRecordedSeq = 0
	for _, state := range auth.ModelStates {
		if state == nil || state.Status == StatusDisabled || (!state.credentialQuotaPropagated && state.Quota.Reason != "credential_quota") {
			continue
		}
		if shadow := state.credentialQuotaShadow; isModelStateActiveCooldown(shadow, now) {
			restored := shadow.cloneShallow()
			restored.Quota = mergeQuotaObservation(restored.Quota, state.Quota)
			*state = *restored
		} else {
			resetModelState(state, now)
		}
	}
	if codexUsageLimitError(auth.LastError).Exists() {
		auth.LastError = nil
		auth.StatusMessage = ""
		auth.Status = StatusActive
	}
	updateAggregatedAvailability(auth, now)
	auth.Generation++
	auth.UpdatedAt = now
	snapshot := auth.Clone()
	m.mu.Unlock()
	releaseMutation()

	reg := registry.GetGlobalRegistry()
	models, epoch := reg.GetModelsAndEpochForClient(snapshot.ID)
	projections := make([]registry.ClientModelProjection, 0, len(models))
	for _, model := range models {
		if model != nil {
			projections = append(projections, m.clientModelProjectionForAuth(snapshot, model.ID, now))
		}
	}
	reg.ApplyClientModelProjections(snapshot.ID, epoch, snapshot.Generation, projections)
	if m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	m.persistCooldownStates(context.Background())
}

func legacyCodexQuotaLimit(auth *Auth, failure *Error) *codexQuotaLimit {
	rejection := codexUsageLimitError(failure)
	reset := time.Unix(rejection.Get("resets_at").Int(), 0)
	// The stored rejection must still govern the credential's deadline.
	if delta := auth.Quota.NextRecoverAt.Sub(reset); delta < -time.Second || delta > time.Second {
		return nil
	}
	return &codexQuotaLimit{
		Plan:          rejection.Get("plan_type").String(),
		WindowMinutes: rejection.Get("limit_window_minutes").Int(),
	}
}

func codexUsageAvailable(auth *Auth, usage ojson.Result, observedAt time.Time) bool {
	limit := auth.Quota.codexLimit
	if limit == nil {
		limit = legacyCodexQuotaLimit(auth, auth.LastError)
	} else if limit.Legacy {
		limit = legacyCodexQuotaLimit(auth, auth.LastError)
		// A sibling result can replace the auth error while the reporting
		// model still holds the rejection that governs the saved quota.
		for _, state := range auth.ModelStates {
			if state == nil || !state.credentialQuotaPropagated {
				continue
			}
			if candidate := legacyCodexQuotaLimit(auth, state.LastError); candidate != nil {
				if limit != nil && !equalCodexQuotaLimit(limit, candidate) {
					return false
				}
				limit = candidate
			}
		}
	}
	accountID, _ := auth.Metadata["account_id"].(string)
	if account := usage.Get("account_id"); account.Exists() && account.String() != accountID {
		return false
	}
	plan := usage.Get("plan_type")
	if limit == nil || limit.Plan == "" || limit.WindowMinutes < 0 || limit.WindowMinutes > 31*24*60 || plan.Type != ojson.String || limit.Plan != plan.String() ||
		hasCodexQuotaValue(usage.Get("rate_limit_reached_type")) {
		return false
	}
	quota := usage.Get("rate_limit")
	additional := usage.Get("additional_rate_limits")
	switch limit.MeteredLimit {
	case "":
		// Without an active limit ID, a separate entitlement could have
		// caused the 429. Only use an explicitly empty set of extra limits.
		if !additional.Exists() || (additional.Type != ojson.Null && (!additional.IsArray() || len(additional.Array()) != 0)) {
			return false
		}
	case "codex":
	default:
		if !additional.IsArray() {
			return false
		}
		quota = ojson.Result{}
		for _, candidate := range additional.Array() {
			if normalizeCodexLimit(candidate.Get("metered_feature").String()) != limit.MeteredLimit {
				continue
			}
			if quota.Exists() {
				return false
			}
			quota = candidate.Get("rate_limit")
			if !quota.IsObject() {
				return false
			}
		}
	}
	if quota.Get("allowed").Type != ojson.True || quota.Get("limit_reached").Type != ojson.False {
		return false
	}

	primary, secondary := quota.Get("primary_window"), quota.Get("secondary_window")
	if limit.WindowMinutes == 0 && (!primary.Exists() || !secondary.Exists()) {
		return false
	}
	matched := false
	for _, window := range []ojson.Result{primary, secondary} {
		if !hasCodexQuotaValue(window) {
			continue
		}
		used := window.Get("used_percent")
		duration := window.Get("limit_window_seconds")
		reset := window.Get("reset_at")
		if used.Type != ojson.Number || used.Float() < 0 || used.Float() >= 100 ||
			duration.Type != ojson.Number || duration.Int() <= 0 || duration.Int() > 31*24*60*60 ||
			reset.Type != ojson.Number || reset.Int() <= observedAt.Unix() || reset.Int()-observedAt.Unix() > duration.Int() {
			return false
		}
		if limit.WindowMinutes > 0 {
			matched = matched || duration.Int() == limit.WindowMinutes*60
		} else {
			oldDeadline := auth.Quota.NextRecoverAt.Round(time.Second).Unix()
			windowStart := time.Unix(reset.Int()-duration.Int(), 0)
			rolledOver := windowStart.After(auth.UpdatedAt) && oldDeadline < reset.Int() &&
				oldDeadline-auth.UpdatedAt.Unix() <= duration.Int()
			matched = matched || reset.Int() == oldDeadline || rolledOver
		}
	}
	return matched
}

func hasCodexQuotaValue(value ojson.Result) bool {
	return value.Exists() && value.Type != ojson.Null
}
