package management

import (
	"net/http"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const codexUsageURL = "https://chatgpt.com/backend-api/wham/usage"

// APICall also accepts caller-supplied credentials and arbitrary destinations.
// Only the dashboard's account-bound OAuth request can affect routing.
func isCodexQuotaRequest(auth *coreauth.Auth, headers map[string]string) bool {
	if auth == nil || !strings.EqualFold(auth.Provider, "codex") || auth.Disabled ||
		!auth.Quota.Exceeded || auth.Quota.Reason != "credential_quota" ||
		!auth.Quota.NextRecoverAt.After(time.Now()) || auth.Attributes["api_key"] != "" {
		return false
	}
	if base := strings.TrimRight(auth.Attributes["base_url"], "/"); base != "" && base != "https://chatgpt.com/backend-api/codex" {
		return false
	}
	for key := range auth.Attributes {
		switch strings.ToLower(key) {
		case "header:authorization", "header:chatgpt-account-id", "header:host", "header:cookie":
			return false
		}
	}
	account, _ := auth.Metadata["account_id"].(string)
	token, _ := auth.Metadata["access_token"].(string)
	if account == "" || strings.TrimSpace(token) == "" {
		return false
	}
	var authorization, accountID string
	for name, value := range headers {
		switch strings.ToLower(name) {
		case "authorization":
			if authorization != "" || value != "Bearer $TOKEN$" {
				return false
			}
			authorization = value
		case "chatgpt-account-id":
			if accountID != "" || value != account {
				return false
			}
			accountID = value
		case "accept", "content-type", "user-agent":
		default:
			return false
		}
	}
	return authorization != "" && accountID != ""
}

func isFreshCodexQuotaResponse(resp *http.Response, startedAt time.Time) bool {
	if resp.StatusCode != http.StatusOK || resp.Request == nil || resp.Request.Response != nil {
		return false
	}
	if age := resp.Header.Get("Age"); age != "" && age != "0" {
		return false
	}
	date, errDate := http.ParseTime(resp.Header.Get("Date"))
	return errDate == nil && !date.Before(startedAt.Truncate(time.Second)) && !date.After(time.Now().Add(time.Second))
}
