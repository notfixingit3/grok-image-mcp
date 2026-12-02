package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTestGrokAuthFile(t *testing.T, dir string, entry grokAuthEntry) string {
	t.Helper()
	path := filepath.Join(dir, "auth.json")
	payload := map[string]grokAuthEntry{
		"https://auth.x.ai::b1a00492-073a-47ea-816f-4c329264a828": entry,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSelectGrokAuthEntryPrefersKnownScope(t *testing.T) {
	store := map[string]grokAuthEntry{
		"other": {Key: "other-token"},
		"https://auth.x.ai::b1a00492-073a-47ea-816f-4c329264a828": {Key: "preferred-token"},
	}
	scope, entry := selectGrokAuthEntry(store)
	if scope != "https://auth.x.ai::b1a00492-073a-47ea-816f-4c329264a828" {
		t.Fatalf("unexpected scope: %q", scope)
	}
	if entry.Key != "preferred-token" {
		t.Fatalf("unexpected token: %q", entry.Key)
	}
}

func TestGrokTokenNeedsRefresh(t *testing.T) {
	future := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339Nano)
	past := time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339Nano)
	soon := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339Nano)

	if grokTokenNeedsRefresh(grokAuthEntry{ExpiresAt: future}) {
		t.Fatal("future token should not need refresh")
	}
	if !grokTokenNeedsRefresh(grokAuthEntry{ExpiresAt: past}) {
		t.Fatal("expired token should need refresh")
	}
	if !grokTokenNeedsRefresh(grokAuthEntry{ExpiresAt: soon}) {
		t.Fatal("soon-to-expire token should need refresh")
	}
}

func TestResolveCredentialPrefersOAuthInAutoMode(t *testing.T) {
	dir := t.TempDir()
	path := writeTestGrokAuthFile(t, dir, grokAuthEntry{
		Key:          "oauth-token",
		RefreshToken: "refresh",
		ExpiresAt:    time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339Nano),
		OIDCClientID: "test-client",
		Email:        "user@example.com",
	})

	t.Setenv("GROK_AUTH_JSON", path)
	t.Setenv("GROK_IMAGE_AUTH", "auto")
	t.Setenv("XAI_API_KEY", "xai-should-not-win")

	token, source := resolveCredential(context.Background())
	if token != "oauth-token" {
		t.Fatalf("token = %q, want oauth-token", token)
	}
	if !strings.HasPrefix(source, "grok_oauth") {
		t.Fatalf("source = %q, want grok_oauth prefix", source)
	}
}

func TestResolveCredentialAPIKeyModeIgnoresOAuth(t *testing.T) {
	dir := t.TempDir()
	path := writeTestGrokAuthFile(t, dir, grokAuthEntry{
		Key:       "oauth-token",
		ExpiresAt: time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339Nano),
	})

	t.Setenv("GROK_AUTH_JSON", path)
	t.Setenv("GROK_IMAGE_AUTH", "api_key")
	t.Setenv("XAI_API_KEY", "xai-env-key")

	token, source := resolveCredential(context.Background())
	if token != "xai-env-key" {
		t.Fatalf("token = %q, want xai-env-key", token)
	}
	if source != "environment" {
		t.Fatalf("source = %q, want environment", source)
	}
}

func TestRefreshGrokOAuthToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("grant_type") != "refresh_token" {
			t.Fatalf("grant_type = %q", r.Form.Get("grant_type"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600,"token_type":"Bearer"}`))
	}))
	defer server.Close()

	originalEndpoint := grokOAuthTokenEndpoint
	grokOAuthTokenEndpoint = server.URL
	t.Cleanup(func() { grokOAuthTokenEndpoint = originalEndpoint })

	entry := grokAuthEntry{
		Key:          "old-access",
		RefreshToken: "old-refresh",
		OIDCClientID: "test-client",
	}

	refreshed, err := refreshGrokOAuthToken(context.Background(), entry)
	if err != nil {
		t.Fatalf("refreshGrokOAuthToken failed: %v", err)
	}
	if refreshed.Key != "new-access" {
		t.Fatalf("refreshed key = %q", refreshed.Key)
	}
	if refreshed.RefreshToken != "new-refresh" {
		t.Fatalf("refreshed refresh token = %q", refreshed.RefreshToken)
	}
	if refreshed.ExpiresAt == "" {
		t.Fatal("expected expires_at to be set")
	}
}

func TestPersistGrokAuthEntryKeepsFieldsItDoesNotModel(t *testing.T) {
	scope := "https://auth.x.ai::test-client"
	path := filepath.Join(t.TempDir(), "auth.json")
	stored := `{"` + scope + `":{"key":"old-access","refresh_token":"old-refresh","expires_at":"2026-01-01T00:00:00.000000Z",` +
		`"user_id":"u-1","principal_id":"p-1","first_name":"Ada","team_zero_data_retention":true}}`
	if err := os.WriteFile(path, []byte(stored), 0600); err != nil {
		t.Fatal(err)
	}

	entry := grokAuthEntry{Key: "new-access", RefreshToken: "new-refresh", ExpiresAt: "2026-01-01T04:00:00.000000Z"}
	if err := persistGrokAuthEntry(path, scope, entry); err != nil {
		t.Fatalf("persistGrokAuthEntry failed: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var written map[string]map[string]any
	if err := json.Unmarshal(data, &written); err != nil {
		t.Fatal(err)
	}
	got := written[scope]
	want := map[string]any{
		"key": "new-access", "refresh_token": "new-refresh", "expires_at": "2026-01-01T04:00:00.000000Z",
		"user_id": "u-1", "principal_id": "p-1", "first_name": "Ada", "team_zero_data_retention": true,
	}
	if len(got) != len(want) {
		t.Fatalf("entry has %d fields, want %d: %v", len(got), len(want), got)
	}
	for name, value := range want {
		if got[name] != value {
			t.Fatalf("%s = %v, want %v", name, got[name], value)
		}
	}
}

func TestPersistGrokAuthEntryReplacesNullScopeAndKeepsOthers(t *testing.T) {
	scope := "https://auth.x.ai::test-client"
	other := "https://accounts.x.ai/sign-in"
	path := filepath.Join(t.TempDir(), "auth.json")
	stored := `{
  "` + scope + `": null,
  "` + other + `": {"key":"other-key","refresh_token":"other-refresh","expires_at":"2026-06-01T00:00:00.000000Z","user_id":"u-other","principal_id":"p-other","first_name":"Grace","team_zero_data_retention":true}
}`
	if err := os.WriteFile(path, []byte(stored), 0600); err != nil {
		t.Fatal(err)
	}

	entry := grokAuthEntry{Key: "new-access", RefreshToken: "new-refresh", ExpiresAt: "2026-01-01T04:00:00.000000Z"}
	if err := persistGrokAuthEntry(path, scope, entry); err != nil {
		t.Fatalf("persistGrokAuthEntry failed: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode = %o, want 0600", info.Mode().Perm())
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var written map[string]map[string]any
	if err := json.Unmarshal(data, &written); err != nil {
		t.Fatal(err)
	}
	if len(written) != 2 {
		t.Fatalf("file has %d scopes, want 2: %v", len(written), written)
	}

	got := written[scope]
	want := map[string]any{
		"key": "new-access", "refresh_token": "new-refresh", "expires_at": "2026-01-01T04:00:00.000000Z",
	}
	if len(got) != len(want) {
		t.Fatalf("null scope has %d fields, want %d: %v", len(got), len(want), got)
	}
	for name, value := range want {
		if got[name] != value {
			t.Fatalf("%s = %v, want %v", name, got[name], value)
		}
	}

	gotOther := written[other]
	wantOther := map[string]any{
		"key": "other-key", "refresh_token": "other-refresh", "expires_at": "2026-06-01T00:00:00.000000Z",
		"user_id": "u-other", "principal_id": "p-other", "first_name": "Grace", "team_zero_data_retention": true,
	}
	if len(gotOther) != len(wantOther) {
		t.Fatalf("other scope has %d fields, want %d: %v", len(gotOther), len(wantOther), gotOther)
	}
	for name, value := range wantOther {
		if gotOther[name] != value {
			t.Fatalf("other scope %s = %v, want %v", name, gotOther[name], value)
		}
	}
}

func TestPersistGrokAuthEntryReplacesTopLevelNull(t *testing.T) {
	scope := "https://auth.x.ai::test-client"
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte("null\n"), 0600); err != nil {
		t.Fatal(err)
	}

	entry := grokAuthEntry{Key: "new-access", RefreshToken: "new-refresh", ExpiresAt: "2026-01-01T04:00:00.000000Z"}
	if err := persistGrokAuthEntry(path, scope, entry); err != nil {
		t.Fatalf("persistGrokAuthEntry failed: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode = %o, want 0600", info.Mode().Perm())
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var written map[string]map[string]any
	if err := json.Unmarshal(data, &written); err != nil {
		t.Fatal(err)
	}
	if len(written) != 1 {
		t.Fatalf("file has %d scopes, want 1: %v", len(written), written)
	}
	got := written[scope]
	want := map[string]any{
		"key": "new-access", "refresh_token": "new-refresh", "expires_at": "2026-01-01T04:00:00.000000Z",
	}
	if len(got) != len(want) {
		t.Fatalf("entry has %d fields, want %d: %v", len(got), len(want), got)
	}
	for name, value := range want {
		if got[name] != value {
			t.Fatalf("%s = %v, want %v", name, got[name], value)
		}
	}
}

func TestCredentialSourceDescription(t *testing.T) {
	if got := credentialSourceDescription("grok_oauth (user@example.com)"); !strings.Contains(got, "subscription OAuth") {
		t.Fatalf("unexpected description: %q", got)
	}
	if got := credentialSourceDescription("environment"); !strings.Contains(got, "XAI_API_KEY") {
		t.Fatalf("unexpected description: %q", got)
	}
}
