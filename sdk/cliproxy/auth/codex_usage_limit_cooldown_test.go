package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func newCoolingCodexUsageLimitAuth(id, model string, recoverAt time.Time, upstreamResetsAt int64) *Auth {
	doc := ojson.NewDocString(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus"}}`)
	_ = doc.Set("error.resets_at", upstreamResetsAt)
	_ = doc.Set("error.resets_in_seconds", int64(time.Until(recoverAt).Seconds()))
	return &Auth{
		ID:       id,
		Provider: "codex",
		Status:   StatusActive,
		ModelStates: map[string]*ModelState{
			model: {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: recoverAt,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: recoverAt,
				},
				LastError: &Error{
					Code:       "usage_limit_reached",
					Message:    doc.String(),
					Retryable:  false,
					HTTPStatus: http.StatusTooManyRequests,
				},
			},
		},
	}
}

func newCoolingTransient429CodexAuth(id, model string, recoverAt time.Time) *Auth {
	return &Auth{
		ID:       id,
		Provider: "codex",
		Status:   StatusActive,
		ModelStates: map[string]*ModelState{
			model: {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: recoverAt,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "rate_limit",
					NextRecoverAt: recoverAt,
				},
				LastError: &Error{
					Code:       "rate_limit_exceeded",
					Message:    `{"detail":"Rate limit exceeded"}`,
					Retryable:  true,
					HTTPStatus: http.StatusTooManyRequests,
				},
			},
		},
	}
}

func TestModelCooldownError_CodexUsageLimitEmitsOpenAIUsageLimitFields(t *testing.T) {
	t.Parallel()

	now := time.Now().Truncate(time.Second)
	earliest := now.Add(45 * time.Minute)
	later := now.Add(3 * time.Hour)
	model := "gpt-6.3-astra"

	authA := newCoolingCodexUsageLimitAuth("codex-a", model, earliest, earliest.Unix())
	authB := newCoolingCodexUsageLimitAuth("codex-b", model, later, later.Unix())

	m := NewManager(nil, &FillFirstSelector{}, nil)
	_, err := m.availableAuthsForRouteModelForRequest(context.Background(), []*Auth{authA, authB}, "codex", model, now, false)
	if err == nil {
		t.Fatal("expected cooldown error, got nil")
	}

	var cooldown *modelCooldownError
	if !errors.As(err, &cooldown) {
		t.Fatalf("error = %T (%v), want *modelCooldownError", err, err)
	}
	body := cooldown.Error()
	if !ojson.Valid(body) {
		t.Fatalf("Error() is not valid JSON: %s", body)
	}
	if got := ojson.Get(body, "error.code").String(); got != "model_cooldown" {
		t.Fatalf("error.code = %q, want model_cooldown: %s", got, body)
	}
	if got := ojson.Get(body, "error.type").String(); got != "usage_limit_reached" {
		t.Fatalf("error.type = %q, want usage_limit_reached: %s", got, body)
	}
	if got := ojson.Get(body, "error.resets_at").Int(); got != earliest.Unix() {
		t.Fatalf("error.resets_at = %d, want %d: %s", got, earliest.Unix(), body)
	}
	wantSec := int64(45 * 60)
	if got := ojson.Get(body, "error.resets_in_seconds").Int(); got != wantSec {
		t.Fatalf("error.resets_in_seconds = %d, want %d: %s", got, wantSec, body)
	}
	if got := ojson.Get(body, "error.reset_seconds").Int(); got != wantSec {
		t.Fatalf("error.reset_seconds = %d, want %d: %s", got, wantSec, body)
	}
}

func TestModelCooldownError_SchedulerSingleAndMixedPathsEmitUsageLimit(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	recoverEarly := now.Add(50 * time.Minute)
	recoverLate := now.Add(2 * time.Hour)
	model := "gpt-6.3-astra-scheduler-usage-limit-test"
	authCodex := newCoolingCodexUsageLimitAuth("codex-sched-usage-limit-a", model, recoverEarly, recoverEarly.Unix())
	authOpenAI := newCoolingCodexUsageLimitAuth("openai-sched-usage-limit-b", model, recoverLate, recoverLate.Unix())
	authOpenAI.Provider = "openai"
	registerSchedulerModels(t, "codex", model, authCodex.ID)
	registerSchedulerModels(t, "openai", model, authOpenAI.ID)

	sched := newAuthScheduler(&FillFirstSelector{})
	sched.rebuild([]*Auth{authCodex, authOpenAI})

	_, errSingle := sched.pickSingle(context.Background(), "codex", model, cliproxyexecutor.Options{}, nil)
	if errSingle == nil {
		t.Fatal("pickSingle() error = nil")
	}
	if got := ojson.Get(errSingle.Error(), "error.type").String(); got != "usage_limit_reached" {
		t.Fatalf("single pick error.type = %q, want usage_limit_reached: %s", got, errSingle.Error())
	}
	if got := ojson.Get(errSingle.Error(), "error.resets_at").Int(); got != recoverEarly.Unix() {
		t.Fatalf("single pick error.resets_at = %d, want %d: %s", got, recoverEarly.Unix(), errSingle.Error())
	}

	_, _, errMixed := sched.pickMixed(context.Background(), []string{"codex", "openai"}, model, cliproxyexecutor.Options{}, nil)
	if errMixed == nil {
		t.Fatal("pickMixed() error = nil")
	}
	if got := ojson.Get(errMixed.Error(), "error.type").String(); got != "usage_limit_reached" {
		t.Fatalf("mixed pick error.type = %q, want usage_limit_reached: %s", got, errMixed.Error())
	}
	if got := ojson.Get(errMixed.Error(), "error.resets_at").Int(); got != recoverEarly.Unix() {
		t.Fatalf("mixed pick error.resets_at = %d, want %d: %s", got, recoverEarly.Unix(), errMixed.Error())
	}
}

func TestModelCooldownError_BodyEnvelopeSurvivesCDSRestore(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	recoverAt := now.Add(40 * time.Minute)
	model := "gpt-6.3-astra-cds-body-envelope-test"

	doc := ojson.NewDocString(`{"body":{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}}`)
	_ = doc.Set("body.error.resets_at", recoverAt.Unix())
	_ = doc.Set("body.error.resets_in_seconds", int64(40*60))

	store := NewFileCooldownStateStore(t.TempDir())
	writer := NewManager(nil, &FillFirstSelector{}, nil)
	writer.SetCooldownStateStore(store)
	authID := "codex-cds-envelope-auth"
	if _, errReg := writer.Register(WithSkipPersist(context.Background()), &Auth{
		ID:       authID,
		Provider: "codex",
		Status:   StatusActive,
	}); errReg != nil {
		t.Fatalf("Register(writer) error = %v", errReg)
	}
	retryAfter := 40 * time.Minute
	writer.MarkResult(context.Background(), Result{
		AuthID:     authID,
		Provider:   "codex",
		Model:      model,
		Success:    false,
		RetryAfter: &retryAfter,
		Error: &Error{
			Message:    doc.String(),
			Retryable:  false,
			HTTPStatus: http.StatusTooManyRequests,
		},
	})

	reader := NewManager(nil, &FillFirstSelector{}, nil)
	reader.SetCooldownStateStore(store)
	if _, errReg := reader.Register(WithSkipPersist(context.Background()), &Auth{
		ID:       authID,
		Provider: "codex",
		Status:   StatusActive,
	}); errReg != nil {
		t.Fatalf("Register(reader) error = %v", errReg)
	}
	if errRestore := reader.RestoreCooldownStates(context.Background()); errRestore != nil {
		t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
	}
	restored, ok := reader.GetByID(authID)
	if !ok || restored == nil {
		t.Fatal("restored auth not found")
	}

	_, err := reader.availableAuthsForRouteModelForRequest(context.Background(), []*Auth{restored}, "codex", model, now, false)
	if err == nil {
		t.Fatal("expected cooldown error after CDS restore, got nil")
	}
	body := err.Error()
	if got := ojson.Get(body, "error.code").String(); got != "model_cooldown" {
		t.Fatalf("error.code = %q, want model_cooldown: %s", got, body)
	}
	if got := ojson.Get(body, "error.type").String(); got != "usage_limit_reached" {
		t.Fatalf("error.type = %q, want usage_limit_reached: %s", got, body)
	}
	gotAt := ojson.Get(body, "error.resets_at").Int()
	if gotAt < recoverAt.Unix()-2 || gotAt > recoverAt.Unix()+2 {
		t.Fatalf("error.resets_at = %d, want ~%d: %s", gotAt, recoverAt.Unix(), body)
	}
}

func TestModelCooldownError_ActiveLayerPrecedence(t *testing.T) {
	t.Parallel()

	now := time.Now().Truncate(time.Second)
	model := "gpt-6.3-astra"
	expiredAt := now.Add(-5 * time.Minute)
	liveAt := now.Add(45 * time.Minute)

	t.Run("expired model error does not mask live credential-wide usage limit", func(t *testing.T) {
		t.Parallel()
		usageDoc := ojson.NewDocString(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`)
		_ = usageDoc.Set("error.resets_at", liveAt.Unix())
		auth := &Auth{
			ID:             "codex-cred-live",
			Provider:       "codex",
			Status:         StatusActive,
			Unavailable:    true,
			NextRetryAfter: liveAt,
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "credential_quota",
				NextRecoverAt: liveAt,
			},
			LastError: &Error{
				Message:    usageDoc.String(),
				HTTPStatus: http.StatusTooManyRequests,
			},
			ModelStates: map[string]*ModelState{
				model: {
					Status:         StatusActive,
					Unavailable:    true,
					NextRetryAfter: expiredAt,
					Quota: QuotaState{
						Exceeded:      true,
						Reason:        "rate_limit",
						NextRecoverAt: expiredAt,
					},
					LastError: &Error{
						Message:    `{"detail":"Rate limit exceeded"}`,
						HTTPStatus: http.StatusTooManyRequests,
					},
				},
			},
		}

		m := NewManager(nil, &FillFirstSelector{}, nil)
		_, err := m.availableAuthsForRouteModelForRequest(context.Background(), []*Auth{auth}, "codex", model, now, false)
		if err == nil {
			t.Fatal("expected cooldown error, got nil")
		}
		if got := ojson.Get(err.Error(), "error.type").String(); got != "usage_limit_reached" {
			t.Fatalf("error.type = %q, want usage_limit_reached: %s", got, err.Error())
		}
	})

	t.Run("expired model usage limit does not mislabel live credential billing cooldown", func(t *testing.T) {
		t.Parallel()
		auth := &Auth{
			ID:             "codex-billing-live",
			Provider:       "codex",
			Status:         StatusActive,
			Unavailable:    true,
			NextRetryAfter: liveAt,
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "credential_quota",
				NextRecoverAt: liveAt,
			},
			LastError: &Error{
				Message:    `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"You exceeded your current quota"}}`,
				HTTPStatus: http.StatusTooManyRequests,
			},
			ModelStates: map[string]*ModelState{
				model: {
					Status:         StatusActive,
					Unavailable:    true,
					NextRetryAfter: expiredAt,
					Quota: QuotaState{
						Exceeded:      true,
						Reason:        "quota",
						NextRecoverAt: expiredAt,
					},
					LastError: &Error{
						Message:    `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`,
						HTTPStatus: http.StatusTooManyRequests,
					},
				},
			},
		}

		m := NewManager(nil, &FillFirstSelector{}, nil)
		_, err := m.availableAuthsForRouteModelForRequest(context.Background(), []*Auth{auth}, "codex", model, now, false)
		if err == nil {
			t.Fatal("expected cooldown error, got nil")
		}
		if ojson.Get(err.Error(), "error.type").Exists() {
			t.Fatalf("expected billing cooldown not to be labeled usage_limit_reached: %s", err.Error())
		}
	})

	t.Run("longer non-quota model cooldown overrides shorter quota cooldown", func(t *testing.T) {
		t.Parallel()
		auth := newCoolingCodexUsageLimitAuth("codex-nonquota-longer", model, now.Add(10*time.Minute), now.Add(10*time.Minute).Unix())
		auth.ModelStates[model].NextRetryAfter = liveAt

		m := NewManager(nil, &FillFirstSelector{}, nil)
		_, err := m.availableAuthsForRouteModelForRequest(context.Background(), []*Auth{auth}, "codex", model, now, false)
		if err == nil {
			t.Fatal("expected cooldown error, got nil")
		}
		if ojson.Get(err.Error(), "error.type").Exists() {
			t.Fatalf("expected longer non-quota NextRetryAfter not to emit usage_limit_reached: %s", err.Error())
		}
	})

	t.Run("longer auth-wide forced cooldown overrides shorter credential quota", func(t *testing.T) {
		t.Parallel()
		shorterQuota := now.Add(20 * time.Minute)
		longerForce := now.Add(2 * time.Hour)
		auth := &Auth{
			ID:                  "codex-force-longer",
			Provider:            "codex",
			Status:              StatusActive,
			Unavailable:         true,
			NextRetryAfter:      longerForce,
			forceCooldownUntil:  longerForce,
			forceCooldownSeeded: true,
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "credential_quota",
				NextRecoverAt: shorterQuota,
			},
			LastError: &Error{
				Message:    `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`,
				HTTPStatus: http.StatusTooManyRequests,
			},
		}

		m := NewManager(nil, &FillFirstSelector{}, nil)
		_, err := m.availableAuthsForRouteModelForRequest(context.Background(), []*Auth{auth}, "codex", model, now, false)
		if err == nil {
			t.Fatal("expected cooldown error, got nil")
		}
		if ojson.Get(err.Error(), "error.type").Exists() {
			t.Fatalf("expected longer auth-wide forced cooldown not to emit usage_limit_reached: %s", err.Error())
		}
	})

	t.Run("in-flight sibling transient error does not hide live credential-wide usage limit", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		cooldownStore := NewFileCooldownStateStore(t.TempDir())
		m := NewManager(nil, &FillFirstSelector{}, nil)
		m.SetCooldownStateStore(cooldownStore)

		auth := &Auth{
			ID:       "codex-sibling-overwrite",
			Provider: "codex",
			Status:   StatusActive,
		}
		if _, err := m.Register(ctx, auth); err != nil {
			t.Fatalf("Register: %v", err)
		}

		// Real credential-scoped 429 from the reporting model marks
		// credentialQuotaPropagated=true on the reporter too.
		usageRetry := 45 * time.Minute
		m.MarkResult(ctx, Result{
			AuthID:          auth.ID,
			Provider:        "codex",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &usageRetry,
			Error: &Error{
				Message:    `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`,
				HTTPStatus: http.StatusTooManyRequests,
			},
		})

		// A concurrent in-flight sibling request fails with 502 and overwrites auth.LastError.
		m.MarkResult(ctx, Result{
			AuthID:   auth.ID,
			Provider: "codex",
			Model:    "gpt-6.2-sol",
			Success:  false,
			Error: &Error{
				Message:    `{"error":{"message":"upstream temporary error"}}`,
				HTTPStatus: http.StatusBadGateway,
			},
		})

		stored, ok := m.GetByID(auth.ID)
		if !ok {
			t.Fatal("expected registered auth")
		}
		if stored.LastError == nil || stored.LastError.HTTPStatus != http.StatusBadGateway {
			t.Fatalf("expected auth.LastError to be overwritten by 502, got %#v", stored.LastError)
		}
		if !stored.ModelStates[model].credentialQuotaPropagated {
			t.Fatal("expected reporting model to have credentialQuotaPropagated=true")
		}

		checkAt := time.Now()
		_, err := m.availableAuthsForRouteModelForRequest(ctx, []*Auth{stored}, "codex", model, checkAt, false)
		if err == nil {
			t.Fatal("expected cooldown error, got nil")
		}
		if got := ojson.Get(err.Error(), "error.type").String(); got != "usage_limit_reached" {
			t.Fatalf("error.type = %q, want usage_limit_reached: %s", got, err.Error())
		}

		// Restoring from .cds must preserve usage_limit_reached provenance even though LastError is 502.
		m2 := NewManager(nil, &FillFirstSelector{}, nil)
		m2.SetCooldownStateStore(cooldownStore)
		if _, err := m2.Register(ctx, &Auth{ID: auth.ID, Provider: "codex", Status: StatusActive}); err != nil {
			t.Fatalf("Register m2: %v", err)
		}
		if err := m2.RestoreCooldownStates(ctx); err != nil {
			t.Fatalf("RestoreCooldownStates: %v", err)
		}
		restored, ok := m2.GetByID(auth.ID)
		if !ok {
			t.Fatal("expected restored auth")
		}
		_, err = m2.availableAuthsForRouteModelForRequest(ctx, []*Auth{restored}, "codex", model, checkAt, false)
		if err == nil {
			t.Fatal("expected cooldown error after .cds restore, got nil")
		}
		if got := ojson.Get(err.Error(), "error.type").String(); got != "usage_limit_reached" {
			t.Fatalf("post-restore error.type = %q, want usage_limit_reached: %s", got, err.Error())
		}
	})

	t.Run("propagated sibling with older usage limit does not mislabel live billing quota", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		cooldownStore := NewFileCooldownStateStore(t.TempDir())
		m := NewManager(nil, &FillFirstSelector{}, nil)
		m.SetCooldownStateStore(cooldownStore)

		auth := &Auth{
			ID:       "codex-billing-propagated-sibling",
			Provider: "codex",
			Status:   StatusActive,
		}
		if _, err := m.Register(ctx, auth); err != nil {
			t.Fatalf("Register: %v", err)
		}

		// Model A first records an older model-scoped usage_limit_reached.
		shortUsage := 20 * time.Minute
		m.MarkResult(ctx, Result{
			AuthID:     auth.ID,
			Provider:   "codex",
			Model:      model,
			Success:    false,
			RetryAfter: &shortUsage,
			Error: &Error{
				Message:    `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`,
				HTTPStatus: http.StatusTooManyRequests,
			},
		})

		// Model B then hits a longer credential-scoped billing quota, propagating
		// its deadline onto model A while preserving model A's older LastError.
		longBilling := 60 * time.Minute
		m.MarkResult(ctx, Result{
			AuthID:          auth.ID,
			Provider:        "codex",
			Model:           "gpt-6.2-sol",
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &longBilling,
			Error: &Error{
				Message:    `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"You exceeded your current quota"}}`,
				HTTPStatus: http.StatusTooManyRequests,
			},
		})

		stored, ok := m.GetByID(auth.ID)
		if !ok {
			t.Fatal("expected registered auth")
		}
		checkAt := time.Now()
		_, err := m.availableAuthsForRouteModelForRequest(ctx, []*Auth{stored}, "codex", model, checkAt, false)
		if err == nil {
			t.Fatal("expected cooldown error, got nil")
		}
		if ojson.Get(err.Error(), "error.type").Exists() {
			t.Fatalf("expected propagated sibling not to mislabel billing quota as usage_limit_reached: %s", err.Error())
		}

		// Even after an in-flight model-scoped usage_limit_reached overwrites auth.LastError,
		// the longer credential-wide billing cooldown remains authoritative.
		tinyUsage := 5 * time.Minute
		m.MarkResult(ctx, Result{
			AuthID:     auth.ID,
			Provider:   "codex",
			Model:      "gpt-6.1-sol",
			Success:    false,
			RetryAfter: &tinyUsage,
			Error: &Error{
				Message:    `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`,
				HTTPStatus: http.StatusTooManyRequests,
			},
		})
		stored, _ = m.GetByID(auth.ID)
		_, err = m.availableAuthsForRouteModelForRequest(ctx, []*Auth{stored}, "codex", model, checkAt, false)
		if err == nil {
			t.Fatal("expected cooldown error, got nil")
		}
		if ojson.Get(err.Error(), "error.type").Exists() {
			t.Fatalf("expected shorter model usage limit not to mislabel active billing credential_quota: %s", err.Error())
		}

		// And after .cds restore, the billing classification still holds.
		m2 := NewManager(nil, &FillFirstSelector{}, nil)
		m2.SetCooldownStateStore(cooldownStore)
		if _, err := m2.Register(ctx, &Auth{ID: auth.ID, Provider: "codex", Status: StatusActive}); err != nil {
			t.Fatalf("Register m2: %v", err)
		}
		if err := m2.RestoreCooldownStates(ctx); err != nil {
			t.Fatalf("RestoreCooldownStates: %v", err)
		}
		restored, _ := m2.GetByID(auth.ID)
		_, err = m2.availableAuthsForRouteModelForRequest(ctx, []*Auth{restored}, "codex", model, checkAt, false)
		if err == nil {
			t.Fatal("expected cooldown error after .cds restore, got nil")
		}
		if ojson.Get(err.Error(), "error.type").Exists() {
			t.Fatalf("post-restore billing quota mislabeled as usage_limit_reached: %s", err.Error())
		}
	})

	t.Run("overlapping credential-wide quotas follow the governing deadline", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		m := NewManager(nil, &FillFirstSelector{}, nil)
		auth := &Auth{ID: "codex-cred-overlap", Provider: "codex", Status: StatusActive}
		if _, err := m.Register(ctx, auth); err != nil {
			t.Fatalf("Register: %v", err)
		}

		// Shorter usage limit first, then longer billing quota extends and governs.
		shortUsage := 20 * time.Minute
		m.MarkResult(ctx, Result{
			AuthID:          auth.ID,
			Provider:        "codex",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &shortUsage,
			Error: &Error{
				Message:    `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`,
				HTTPStatus: http.StatusTooManyRequests,
			},
		})
		longBilling := 60 * time.Minute
		m.MarkResult(ctx, Result{
			AuthID:          auth.ID,
			Provider:        "codex",
			Model:           "gpt-6.2-sol",
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &longBilling,
			Error: &Error{
				Message:    `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"You exceeded your current quota"}}`,
				HTTPStatus: http.StatusTooManyRequests,
			},
		})
		stored, _ := m.GetByID(auth.ID)
		_, err := m.availableAuthsForRouteModelForRequest(ctx, []*Auth{stored}, "codex", model, time.Now(), false)
		if err == nil {
			t.Fatal("expected cooldown error, got nil")
		}
		if ojson.Get(err.Error(), "error.type").Exists() {
			t.Fatalf("expected longer billing quota to supersede shorter usage limit: %s", err.Error())
		}

		// Conversely, a shorter billing report cannot overwrite a longer usage limit.
		auth2 := &Auth{ID: "codex-cred-overlap-reverse", Provider: "codex", Status: StatusActive}
		if _, err := m.Register(ctx, auth2); err != nil {
			t.Fatalf("Register auth2: %v", err)
		}
		longUsage := 60 * time.Minute
		m.MarkResult(ctx, Result{
			AuthID:          auth2.ID,
			Provider:        "codex",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &longUsage,
			Error: &Error{
				Message:    `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`,
				HTTPStatus: http.StatusTooManyRequests,
			},
		})
		shortBilling := 20 * time.Minute
		m.MarkResult(ctx, Result{
			AuthID:          auth2.ID,
			Provider:        "codex",
			Model:           "gpt-6.2-sol",
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &shortBilling,
			Error: &Error{
				Message:    `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"You exceeded your current quota"}}`,
				HTTPStatus: http.StatusTooManyRequests,
			},
		})
		stored2, _ := m.GetByID(auth2.ID)
		_, err = m.availableAuthsForRouteModelForRequest(ctx, []*Auth{stored2}, "codex", model, time.Now(), false)
		if err == nil {
			t.Fatal("expected cooldown error, got nil")
		}
		if got := ojson.Get(err.Error(), "error.type").String(); got != "usage_limit_reached" {
			t.Fatalf("error.type = %q, want usage_limit_reached when longer usage limit still governs: %s", got, err.Error())
		}
	})

	t.Run("legacy .cds records seed provenance before subsequent sibling failures", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		legacyUntil := time.Now().Add(45 * time.Minute).Truncate(time.Second)

		// 1. Legacy .cds credential-wide usage_limit_reached (provenance flags omitted)
		// survives a subsequent sibling 502 overwriting auth.LastError.
		usageStore := NewFileCooldownStateStore(t.TempDir())
		if err := usageStore.Save(ctx, []CooldownStateRecord{
			{
				Provider:       "codex",
				AuthID:         "codex-legacy-usage",
				Status:         "cooling",
				NextRetryAfter: legacyUntil,
				Reason:         "credential_quota",
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "credential_quota",
					NextRecoverAt: legacyUntil,
				},
				LastError: &Error{
					Message:    `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`,
					HTTPStatus: http.StatusTooManyRequests,
				},
				UpdatedAt: time.Now(),
			},
		}); err != nil {
			t.Fatalf("Save legacy usage .cds: %v", err)
		}
		mUsage := NewManager(nil, &FillFirstSelector{}, nil)
		mUsage.SetCooldownStateStore(usageStore)
		if _, err := mUsage.Register(ctx, &Auth{ID: "codex-legacy-usage", Provider: "codex", Status: StatusActive}); err != nil {
			t.Fatalf("Register legacy usage auth: %v", err)
		}
		if err := mUsage.RestoreCooldownStates(ctx); err != nil {
			t.Fatalf("RestoreCooldownStates legacy usage: %v", err)
		}
		mUsage.MarkResult(ctx, Result{
			AuthID:   "codex-legacy-usage",
			Provider: "codex",
			Model:    "gpt-6.2-sol",
			Success:  false,
			Error: &Error{
				Message:    `{"error":{"message":"upstream temporary error"}}`,
				HTTPStatus: http.StatusBadGateway,
			},
		})
		storedUsage, _ := mUsage.GetByID("codex-legacy-usage")
		_, err := mUsage.availableAuthsForRouteModelForRequest(ctx, []*Auth{storedUsage}, "codex", model, time.Now(), false)
		if err == nil {
			t.Fatal("expected cooldown error, got nil")
		}
		if got := ojson.Get(err.Error(), "error.type").String(); got != "usage_limit_reached" {
			t.Fatalf("legacy usage .cds error.type = %q, want usage_limit_reached after sibling 502: %s", got, err.Error())
		}

		// 2. Legacy .cds credential-wide billing cooldown (provenance flags omitted)
		// cannot be relabeled by a shorter sibling usage_limit_reached 429.
		billingStore := NewFileCooldownStateStore(t.TempDir())
		if err := billingStore.Save(ctx, []CooldownStateRecord{
			{
				Provider:       "codex",
				AuthID:         "codex-legacy-billing",
				Status:         "cooling",
				NextRetryAfter: legacyUntil,
				Reason:         "credential_quota",
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "credential_quota",
					NextRecoverAt: legacyUntil,
				},
				LastError: &Error{
					Message:    `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"You exceeded your current quota"}}`,
					HTTPStatus: http.StatusTooManyRequests,
				},
				UpdatedAt: time.Now(),
			},
		}); err != nil {
			t.Fatalf("Save legacy billing .cds: %v", err)
		}
		mBilling := NewManager(nil, &FillFirstSelector{}, nil)
		mBilling.SetCooldownStateStore(billingStore)
		if _, err := mBilling.Register(ctx, &Auth{ID: "codex-legacy-billing", Provider: "codex", Status: StatusActive}); err != nil {
			t.Fatalf("Register legacy billing auth: %v", err)
		}
		if err := mBilling.RestoreCooldownStates(ctx); err != nil {
			t.Fatalf("RestoreCooldownStates legacy billing: %v", err)
		}
		shortUsage := 5 * time.Minute
		mBilling.MarkResult(ctx, Result{
			AuthID:     "codex-legacy-billing",
			Provider:   "codex",
			Model:      "gpt-6.2-sol",
			Success:    false,
			RetryAfter: &shortUsage,
			Error: &Error{
				Message:    `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`,
				HTTPStatus: http.StatusTooManyRequests,
			},
		})
		storedBilling, _ := mBilling.GetByID("codex-legacy-billing")
		_, err = mBilling.availableAuthsForRouteModelForRequest(ctx, []*Auth{storedBilling}, "codex", model, time.Now(), false)
		if err == nil {
			t.Fatal("expected cooldown error, got nil")
		}
		if ojson.Get(err.Error(), "error.type").Exists() {
			t.Fatalf("legacy billing .cds mislabeled as usage_limit_reached after shorter sibling usage limit: %s", err.Error())
		}
	})
}

func TestModelCooldownError_MixedTransientAndUsageLimitDoesNotClaimUsageLimit(t *testing.T) {
	t.Parallel()

	now := time.Now().Truncate(time.Second)
	model := "gpt-6.2-sol"
	authQuota := newCoolingCodexUsageLimitAuth("codex-quota", model, now.Add(2*time.Hour), now.Add(2*time.Hour).Unix())
	authTransient := newCoolingTransient429CodexAuth("codex-transient", model, now.Add(15*time.Second))

	m := NewManager(nil, &FillFirstSelector{}, nil)
	_, err := m.availableAuthsForRouteModelForRequest(context.Background(), []*Auth{authQuota, authTransient}, "codex", model, now, false)
	if err == nil {
		t.Fatal("expected cooldown error, got nil")
	}
	body := err.Error()
	if got := ojson.Get(body, "error.code").String(); got != "model_cooldown" {
		t.Fatalf("error.code = %q, want model_cooldown: %s", got, body)
	}
	if ojson.Get(body, "error.type").Exists() {
		t.Fatalf("expected no error.type when a sibling is only in transient 429 cooldown: %s", body)
	}
	if ojson.Get(body, "error.resets_at").Exists() {
		t.Fatalf("expected no error.resets_at when a sibling is only in transient 429 cooldown: %s", body)
	}
}

func TestModelCooldownError_ClaudeCooldownDoesNotEmitUsageLimitReached(t *testing.T) {
	t.Parallel()

	err := newModelCooldownErrorForCandidates(
		"claude-opus-5-5",
		"claude",
		30*time.Minute,
		errors.New(`{"type":"error","error":{"type":"rate_limit_error","message":"rate limited"}}`),
		true,
		nil,
	).withUsageLimitMetadata(true, time.Now().Add(30*time.Minute))

	body := err.Error()
	if ojson.Get(body, "error.type").Exists() {
		t.Fatalf("expected Claude cooldown not to emit usage_limit_reached: %s", body)
	}
}

func TestRestoreModelCooldownErrorModel_PreservesUsageLimitMetadata(t *testing.T) {
	t.Parallel()

	resetAt := time.Now().Add(40 * time.Minute).Truncate(time.Second)
	orig := newModelCooldownErrorForCandidates("", "codex", 40*time.Minute, nil, false, nil).
		withUsageLimitMetadata(true, resetAt)
	restored := restoreModelCooldownErrorModel(orig, "gpt-6.3-astra")
	body := restored.Error()
	if got := ojson.Get(body, "error.model").String(); got != "gpt-6.3-astra" {
		t.Fatalf("error.model = %q, want gpt-6.3-astra: %s", got, body)
	}
	if got := ojson.Get(body, "error.type").String(); got != "usage_limit_reached" {
		t.Fatalf("error.type = %q, want usage_limit_reached: %s", got, body)
	}
	if got := ojson.Get(body, "error.resets_at").Int(); got != resetAt.Unix() {
		t.Fatalf("error.resets_at = %d, want %d: %s", got, resetAt.Unix(), body)
	}
}

func TestPoolCooldownTerminalError_RewritesExistingResetFieldsToPoolDeadline(t *testing.T) {
	t.Parallel()

	earlier := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	later := time.Now().Add(5 * time.Hour).Truncate(time.Second)

	doc := ojson.NewDocString(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus"}}`)
	_ = doc.Set("error.resets_at", later.Unix())
	_ = doc.Set("error.resets_in_seconds", int64(5*3600))

	wrapped := &poolCooldownTerminalError{
		cause:    errors.New(doc.String()),
		deadline: earlier,
	}
	gotBody := wrapped.Error()
	if got := ojson.Get(gotBody, "error.type").String(); got != "usage_limit_reached" {
		t.Fatalf("error.type = %q, want usage_limit_reached: %s", got, gotBody)
	}
	if got := ojson.Get(gotBody, "error.resets_at").Int(); got != earlier.Unix() {
		t.Fatalf("error.resets_at = %d, want %d: %s", got, earlier.Unix(), gotBody)
	}
	gotIn := ojson.Get(gotBody, "error.resets_in_seconds").Int()
	if gotIn < 7198 || gotIn > 7201 {
		t.Fatalf("error.resets_in_seconds = %d, want ~7200: %s", gotIn, gotBody)
	}

	// body.error.* envelope resets are rewritten too.
	bodyDoc := ojson.NewDocString(`{"body":{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}}`)
	_ = bodyDoc.Set("body.error.resets_at", later.Unix())
	_ = bodyDoc.Set("body.error.resets_in_seconds", int64(5*3600))
	bodyWrapped := &poolCooldownTerminalError{
		cause:    errors.New(bodyDoc.String()),
		deadline: earlier,
	}
	gotEnvelope := bodyWrapped.Error()
	if got := ojson.Get(gotEnvelope, "body.error.resets_at").Int(); got != earlier.Unix() {
		t.Fatalf("body.error.resets_at = %d, want %d: %s", got, earlier.Unix(), gotEnvelope)
	}
	gotEnvIn := ojson.Get(gotEnvelope, "body.error.resets_in_seconds").Int()
	if gotEnvIn < 7198 || gotEnvIn > 7201 {
		t.Fatalf("body.error.resets_in_seconds = %d, want ~7200: %s", gotEnvIn, gotEnvelope)
	}

	// Errors without resets_at / resets_in_seconds must stay verbatim.
	plain := `{"error":{"type":"rate_limit_error","message":"limit reached"}}`
	plainWrapped := &poolCooldownTerminalError{
		cause:    errors.New(plain),
		deadline: earlier,
	}
	if got := plainWrapped.Error(); got != plain {
		t.Fatalf("plain wrapped Error() = %q, want %q", got, plain)
	}
}
