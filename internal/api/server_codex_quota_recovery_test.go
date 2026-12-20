package api

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexDashboardQuotaRestoresRouting(t *testing.T) {
	const primaryModel = "gpt-5.4"
	const siblingModel = "gpt-5.4-mini"
	const otherModel = "gpt-5.4-nano"
	const plus = "test-plus-account"
	const edu = "test-edu-account"

	type quotaResponse struct {
		body string
		age  string
		race func()
	}
	var plusUsage atomic.Pointer[quotaResponse]
	var plusRestored atomic.Bool
	var inferenceCalls atomic.Int32
	oldReset := time.Now().Add(20 * time.Minute).Unix()
	usage := func(plan string, allowed bool, used, duration int, reset int64) string {
		return fmt.Sprintf(`{"plan_type":%q,"rate_limit":{"allowed":%t,"limit_reached":%t,"primary_window":{"used_percent":%d,"limit_window_seconds":%d,"reset_at":%d},"secondary_window":null},"additional_rate_limits":null}`,
			plan, allowed, !allowed, used, duration, reset)
	}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := r.Header.Get("Chatgpt-Account-Id")
		if (account != plus && account != edu) || r.Header.Get("Authorization") != "Bearer token-"+account {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			w.Header().Set("Content-Type", "application/json")
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if account == edu {
				_, _ = fmt.Fprint(w, usage("edu", false, 100, 604800, oldReset))
				return
			}
			response := plusUsage.Load()
			if response.race != nil {
				response.race()
			}
			if response.age != "" {
				w.Header().Set("Age", response.age)
			}
			_, _ = fmt.Fprint(w, response.body)
		case "/backend-api/codex/responses":
			inferenceCalls.Add(1)
			if account == edu || !plusRestored.Load() {
				w.Header().Set("X-Codex-Active-Limit", "codex")
				w.WriteHeader(http.StatusTooManyRequests)
				plan, minutes := "plus", 300
				if account == edu {
					plan, minutes = "edu", 10080
				}
				_, _ = fmt.Fprintf(w, `{"error":{"type":"usage_limit_reached","plan_type":%q,"limit_window_minutes":%d,"resets_at":%d}}`, plan, minutes, oldReset)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"from-plus\",\"status\":\"completed\",\"output\":[]}}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	transport := upstream.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com" // httptest certificate
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "chatgpt.com:443" {
			return nil, fmt.Errorf("unexpected test upstream %s", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	previousTransport := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = previousTransport
		transport.CloseIdleConnections()
	})

	t.Setenv("MANAGEMENT_PASSWORD", "test-password")
	s := newTestServer(t)
	manager := s.handlers.AuthManager
	manager.SetRetryConfig(0, 0, 0)
	manager.SetRoundTripperProvider(codexQuotaTestTransport{transport})
	manager.RegisterExecutor(executor.NewCodexExecutor(s.getConfig()))
	store := auth.NewFileCooldownStateStore(t.TempDir())
	if !manager.SwapCooldownStateStore(t.Context(), store, false) {
		t.Fatal("could not install temporary cooldown store")
	}

	models := []*registry.ModelInfo{{ID: primaryModel}, {ID: siblingModel}, {ID: otherModel}}
	for _, account := range []string{plus, edu} {
		registry.GetGlobalRegistry().RegisterClient(account, "codex", models)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(account) })
		claims := fmt.Sprintf(`{"https://api.openai.com/auth":{"chatgpt_account_id":%q}}`, account)
		credential := &auth.Auth{
			ID: account, Provider: "codex", Status: auth.StatusActive,
			Attributes: map[string]string{"path": filepath.Join(s.getConfig().AuthDir, account+".json")},
			Metadata: map[string]any{
				"account_id": account, "access_token": "token-" + account,
				"id_token": "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".",
			},
		}
		if _, errRegister := manager.Register(t.Context(), credential); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	manager.MarkResult(t.Context(), auth.Result{
		AuthID: plus, Provider: "codex", Model: otherModel,
		Error: &auth.Error{HTTPStatus: http.StatusNotFound, Code: "model_not_found", Message: "independent model failure"},
	})

	send := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		s.Handler().ServeHTTP(recorder, req)
		return recorder
	}
	infer := func(model string) *httptest.ResponseRecorder {
		return send(http.MethodPost, "/v1/responses", "test-key", fmt.Sprintf(`{"model":%q,"input":"hello"}`, model))
	}

	if response := infer(primaryModel); response.Code != http.StatusTooManyRequests || inferenceCalls.Load() != 2 {
		t.Fatalf("upstream 429 setup: status=%d attempted=%d body=%s", response.Code, inferenceCalls.Load(), response.Body)
	}
	requireCooldown := func(t *testing.T) {
		t.Helper()
		before := inferenceCalls.Load()
		response := infer(siblingModel)
		if response.Code != http.StatusTooManyRequests ||
			!strings.Contains(response.Body.String(), "model_cooldown") || inferenceCalls.Load() != before {
			t.Fatalf("expected local model cooldown: status=%d attempted=%d body=%s", response.Code, inferenceCalls.Load()-before, response.Body)
		}
	}
	requireCooldown(t)

	// Copy the auth index and account ID from the credentials response, as the
	// panel does. The mock upstream independently checks both account and token.
	list := send(http.MethodGet, "/v8/management/credentials", "test-password", "")
	if list.Code != http.StatusOK {
		t.Fatalf("list dashboard credentials: status=%d body=%s", list.Code, list.Body)
	}
	indexes := make(map[string]string)
	for _, entry := range ojson.GetBytesNoCopy(list.Body.Bytes(), "files").Array() {
		indexes[entry.Get("id_token.chatgpt_account_id").String()] = entry.Get("auth_index").String()
	}
	if indexes[plus] == "" || indexes[edu] == "" || indexes[plus] == indexes[edu] {
		t.Fatal("dashboard credentials are missing distinct account IDs or auth indexes")
	}
	refresh := func(t *testing.T, route, index, account string, wantStatus int) {
		t.Helper()
		body := fmt.Sprintf(`{"authIndex":%q,"method":"GET","url":"https://chatgpt.com/backend-api/wham/usage","header":{"Authorization":"Bearer $TOKEN$","Chatgpt-Account-Id":%q,"Content-Type":"application/json","User-Agent":"codex-tui/test"}}`, index, account)
		response := send(http.MethodPost, route, "test-password", body)
		if status := ojson.GetBytesNoCopy(response.Body.Bytes(), "status_code").Int(); response.Code != http.StatusOK || status != int64(wantStatus) {
			t.Fatalf("dashboard refresh: status=%d upstream=%d body=%s", response.Code, status, response.Body)
		}
	}

	const refreshRoute = "/v8/management/requests/api-call"
	freshReset := time.Now().Add(4 * time.Hour).Unix()
	healthy := usage("plus", true, 0, 18000, freshReset)
	refresh(t, refreshRoute, indexes[edu], edu, http.StatusOK)
	requireCooldown(t)

	for _, tc := range []struct {
		name     string
		route    string
		response quotaResponse
	}{
		{"different window", refreshRoute, quotaResponse{body: usage("plus", true, 0, 604800, freshReset)}},
		{"different plan", refreshRoute, quotaResponse{body: usage("pro", true, 0, 18000, freshReset)}},
		{"cached response", refreshRoute, quotaResponse{body: healthy, age: "10"}},
		{"legacy endpoint", "/v0/management/api-call", quotaResponse{body: healthy}},
		{"new 429 during probe", refreshRoute, quotaResponse{body: healthy, race: func() {
			ctx := logging.WithResponseHeadersHolder(t.Context())
			logging.SetResponseHeaders(ctx, http.Header{"X-Codex-Active-Limit": {"codex"}})
			delay := time.Until(time.Unix(oldReset, 0))
			manager.MarkResult(ctx, auth.Result{
				AuthID: plus, Provider: "codex", Model: primaryModel, CredentialScope: true,
				Error:      &auth.Error{HTTPStatus: http.StatusTooManyRequests, Message: fmt.Sprintf(`{"type":"usage_limit_reached","plan_type":"plus","limit_window_minutes":300,"resets_at":%d}`, oldReset)},
				RetryAfter: &delay,
			})
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plusUsage.Store(&tc.response)
			refresh(t, tc.route, indexes[plus], plus, http.StatusOK)
			requireCooldown(t)
		})
	}

	refresh(t, refreshRoute, indexes[edu], plus, http.StatusUnauthorized)
	requireCooldown(t)
	plusUsage.Store(&quotaResponse{body: healthy})
	refresh(t, refreshRoute, indexes[plus], plus, http.StatusOK)
	plusRestored.Store(true)
	if response := infer(siblingModel); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "from-plus") {
		t.Fatalf("recovered Plus credential did not route: status=%d body=%s", response.Code, response.Body)
	}
	plusAuth, _ := manager.GetByID(plus)
	eduAuth, _ := manager.GetByID(edu)
	if plusAuth.Quota.Reason == "credential_quota" || eduAuth.Quota.Reason != "credential_quota" {
		t.Fatalf("unexpected account cooldowns: Plus=%q Edu=%q", plusAuth.Quota.Reason, eduAuth.Quota.Reason)
	}
	if block := plusAuth.ModelStates[otherModel]; block == nil || block.LastError == nil || block.LastError.Message != "independent model failure" || !block.NextRetryAfter.After(time.Now()) {
		t.Fatalf("independent model cooldown lost: %+v", block)
	}
	records, errLoad := store.Load(t.Context())
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	var keptEdu, keptIndependent bool
	for _, record := range records {
		if record.AuthID == plus && record.Model != otherModel {
			t.Fatalf("stale Plus cooldown was persisted: %+v", record)
		}
		keptEdu = keptEdu || (record.AuthID == edu && record.Model == "")
		keptIndependent = keptIndependent || (record.AuthID == plus && record.Model == otherModel)
	}
	if !keptEdu || !keptIndependent {
		t.Fatalf("unrelated cooldowns missing from store: Edu=%t model=%t", keptEdu, keptIndependent)
	}
}

type codexQuotaTestTransport struct {
	http.RoundTripper
}

func (p codexQuotaTestTransport) RoundTripperFor(*auth.Auth) http.RoundTripper {
	return p.RoundTripper
}
