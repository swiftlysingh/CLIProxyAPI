package auth

import (
	"fmt"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

func TestCodexQuotaUsageMatchesCooldown(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 27, 30, 0, time.UTC)
	oldReset := now.Add(20 * time.Minute)
	oldFailure := now.Add(-90 * time.Minute)
	freshReset := now.Truncate(time.Minute).Add(5 * time.Hour)
	legacy := &Auth{
		UpdatedAt: oldFailure,
		Quota:     QuotaState{NextRecoverAt: oldReset},
		LastError: &Error{HTTPStatus: 429, Message: fmt.Sprintf(`{"error":{"type":"usage_limit_reached","plan_type":"plus","resets_at":%d}}`, oldReset.Unix())},
		Metadata:  map[string]any{"account_id": "test-account"},
	}
	rate := func(used, seconds int, reset time.Time) string {
		return fmt.Sprintf(`{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":%d,"limit_window_seconds":%d,"reset_at":%d},"secondary_window":null}`,
			used, seconds, reset.Unix())
	}
	available := rate(0, 18000, freshReset)
	exhausted := rate(100, 18000, freshReset)
	additional := fmt.Sprintf(`[{"metered_feature":"codex_bengalfox","limit_name":"GPT-5.3-Codex-Spark","rate_limit":%s}]`, available)
	named := &codexQuotaLimit{Plan: "plus", MeteredLimit: "codex_bengalfox", WindowMinutes: 300}
	for _, tc := range []struct {
		name       string
		limit      *codexQuotaLimit
		main       string
		additional string
		want       bool
	}{
		{"legacy reset of base window", nil, available, "null", true},
		{"legacy different window", nil, rate(0, 3600, now.Add(time.Minute)), "null", false},
		{"legacy unknown entitlement", nil, available, additional, false},
		{"legacy incomplete entitlement list", nil, available, "{}", false},
		{"named entitlement recovered", named, available, additional, true},
		{"named entitlement absent", named, available, "null", false},
		{"named entitlement exhausted", named, available, fmt.Sprintf(`[{"metered_feature":"codex_bengalfox","rate_limit":%s}]`, exhausted), false},
		{"overlapping cooldown evidence", &codexQuotaLimit{}, available, "null", false},
		{"provider window contradicts allowed flag", nil, exhausted, "null", false},
		{"provider flags missing", nil, `{"primary_window":{"used_percent":0,"limit_window_seconds":18000}}`, "null", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			credential := legacy.Clone()
			credential.Quota.codexLimit = tc.limit
			usage := ojson.Parse(fmt.Sprintf(`{"account_id":"test-account","plan_type":"plus","rate_limit":%s,"additional_rate_limits":%s}`, tc.main, tc.additional))
			if got := codexUsageAvailable(credential, usage, now); got != tc.want {
				t.Fatalf("available = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCodexQuotaRestoresDeployedCooldownRecord(t *testing.T) {
	now := time.Now()
	failedAt := now.Add(-time.Hour).Truncate(time.Second)
	oldReset := now.Add(20 * time.Minute).Truncate(time.Second)
	newReset := now.Add(5*time.Hour - time.Minute).Truncate(time.Second)
	store := NewFileCooldownStateStore(t.TempDir())
	// The deployed format kept a usage-limit marker on the credential
	// even when a later model error replaced its LastError.
	if errSave := store.Save(t.Context(), []CooldownStateRecord{
		{
			AuthID: "codex-plus", Provider: "codex", NextRetryAfter: oldReset, UpdatedAt: failedAt,
			Quota:             QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: oldReset},
			UsageLimitReached: true, UsageLimitReachedEvaluated: true,
			LastError: &Error{HTTPStatus: 503, Message: "unrelated model error"},
		},
		{
			AuthID: "codex-plus", Provider: "codex", Model: "gpt-5.4", NextRetryAfter: oldReset, UpdatedAt: failedAt,
			Quota:                     QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: oldReset},
			CredentialQuotaPropagated: true,
			LastError:                 &Error{HTTPStatus: 429, Message: fmt.Sprintf(`{"type":"usage_limit_reached","plan_type":"plus","resets_at":%d}`, oldReset.Unix())},
		},
	}); errSave != nil {
		t.Fatal(errSave)
	}
	manager := NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(t.Context(), &Auth{ID: "codex-plus", Provider: "codex", Status: StatusActive}); errRegister != nil {
		t.Fatal(errRegister)
	}
	manager.SetCooldownStateStore(store)
	if errRestore := manager.RestoreCooldownStates(t.Context()); errRestore != nil {
		t.Fatal(errRestore)
	}
	before, _ := manager.GetByID("codex-plus")
	if IsAuthAvailableForModel(before, "gpt-5.4", now) {
		t.Fatal("persisted credential was not cooling")
	}

	usage := fmt.Appendf(nil, `{"plan_type":"plus","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":null},"additional_rate_limits":null}`, newReset.Unix())
	manager.ReconcileCodexQuota(t.Context(), before, usage, now)
	after, _ := manager.GetByID("codex-plus")
	if !IsAuthAvailableForModel(after, "gpt-5.4", now) {
		t.Fatal("deployed cooldown record was not released")
	}
	if after.LastError == nil || after.LastError.Message != "unrelated model error" {
		t.Fatal("recovery dropped the unrelated error")
	}
	persisted, errLoad := store.Load(t.Context())
	if errLoad != nil || len(persisted) != 0 {
		t.Fatalf("store retained recovered cooldown: count=%d err=%v", len(persisted), errLoad)
	}
}
