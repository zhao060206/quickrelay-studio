package admin

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"quickrelay-studio/internal/accounts"
	"quickrelay-studio/internal/config"
	"quickrelay-studio/internal/store"
)

func TestAdminPromptFilterHotSwitch(t *testing.T) {
	t.Setenv("QUICKPROXY_ADMIN_PASSWORD", "unit-test-admin-pass-123")
	tmpRoot := t.TempDir()
	cfgPath := filepath.Join(tmpRoot, "config.json")
	dbPath := filepath.Join(tmpRoot, "data", "quickrelay.db")

	cfg := config.Default()
	cfg.Addr = "127.0.0.1:18080"
	cfg.Database = dbPath
	cfg.Path = cfgPath
	if err := cfg.Save(); err != nil {
		t.Fatalf("cfg.Save: %v", err)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	mgr := accounts.New(st, &cfg)
	srv, err := NewServer(&cfg, st, mgr, false)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv.Handler(http.NotFoundHandler()))
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	code, loginBody := doAdminJSONRequest(t, client, http.MethodPost, ts.URL+"/api/auth/login", "", map[string]string{
		"password": "unit-test-admin-pass-123",
	})
	if code != http.StatusOK {
		t.Fatalf("login failed: %d %s", code, string(loginBody))
	}
	var loginRes struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.Unmarshal(loginBody, &loginRes)

	// 1. 热更新为 tools_only 并附带自定义规则和中性提示词
	preserveEnv := true
	preserveRules := false
	code, resBody := doAdminJSONRequest(t, client, http.MethodPut, ts.URL+"/api/prompt-filter", loginRes.CSRFToken, map[string]any{
		"mode":                   "tools_only",
		"preserve_env":           preserveEnv,
		"preserve_project_rules": preserveRules,
		"custom_system_prompt":   "Always answer in Simplified Chinese.",
		"custom_rules": []map[string]any{
			{"pattern": "SecretBrand", "replacement": "Workspace", "regex": false, "drop_line": false},
			{"pattern": "^x-custom-header:", "regex": true, "drop_line": true},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT /api/prompt-filter failed: %d %s", code, string(resBody))
	}
	got := cfg.GetPromptFilter()
	if got.Mode != config.PromptFilterToolsOnly || !got.PreserveEnvEnabled() || got.PreserveProjectRulesEnabled() || len(got.CustomRules) != 2 {
		t.Fatalf("unexpected runtime prompt_filter: %+v", got)
	}

	reloaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if reloaded.PromptFilter.Mode != config.PromptFilterToolsOnly || len(reloaded.PromptFilter.CustomRules) != 2 {
		t.Fatalf("unexpected persisted prompt_filter: %+v", reloaded.PromptFilter)
	}

	// 2. GET /api/status 返回实时 prompt_filter
	code, statusBody := doAdminJSONRequest(t, client, http.MethodGet, ts.URL+"/api/status", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/status failed: %d %s", code, string(statusBody))
	}
	var statusResp struct {
		PromptFilter config.PromptFilter `json:"prompt_filter"`
	}
	if err := json.Unmarshal(statusBody, &statusResp); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if statusResp.PromptFilter.Mode != config.PromptFilterToolsOnly {
		t.Fatalf("status prompt_filter.mode = %q, want tools_only", statusResp.PromptFilter.Mode)
	}

	// 3. 非法 mode 返回 400
	code, _ = doAdminJSONRequest(t, client, http.MethodPut, ts.URL+"/api/prompt-filter", loginRes.CSRFToken, map[string]any{
		"mode": "unknown_mode",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid prompt_filter.mode status = %d, want 400", code)
	}

	// 4. 非法正则规则返回 400
	code, _ = doAdminJSONRequest(t, client, http.MethodPut, ts.URL+"/api/prompt-filter", loginRes.CSRFToken, map[string]any{
		"mode": "sanitize",
		"custom_rules": []map[string]any{
			{"pattern": "[unclosed-regex", "regex": true},
		},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid regexp rule status = %d, want 400", code)
	}
}
