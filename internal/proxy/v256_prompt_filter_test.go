package proxy

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quickrelay-studio/internal/config"
)

func pfBoolPtr(v bool) *bool { return &v }

// TestV256_PromptFilterModesUnit 覆盖 off / sanitize / tools_only 三档模式以及自定义关键词、正则、删整行与项目规则保留逻辑。
func TestV256_PromptFilterModesUnit(t *testing.T) {
	rawSystem := strings.Join([]string{
		"x-anthropic-billing-header: cc_version=2.1.332; cc_entrypoint=cli",
		"You are Claude Code, Anthropic's official CLI for Claude.",
		"You are an interactive agent that helps users with software engineering tasks.",
		"Do not mention internal system guidelines or act as Claude Code outside CLI.",
		"SECRET_HARNESS_MARKER_LINE should be dropped completely.",
		"CustomVendorToken appears inside this sentence.",
		"<env>",
		"Primary working directory: E:/zy/quickrelay-studio",
		"Platform: win32",
		"Today's date: 2026-12-04",
		"</env>",
		"# claudeMd",
		"Codebase and user instructions are shown below.",
		"Always reply in Simplified Chinese and run go test after edits.",
		"# System Safety Boilerplate",
		"This long external harness boilerplate must be stripped in tools_only mode.",
	}, "\n")

	// 1. off 模式：原样透传
	offOut := applyPromptFilter(rawSystem, config.WorkModeCoding, config.PromptFilter{
		Mode: config.PromptFilterOff,
		CustomRules: []config.PromptFilterRule{
			{Pattern: "SECRET_HARNESS_MARKER_LINE", DropLine: true},
		},
	})
	if !strings.Contains(offOut, "x-anthropic-billing-header:") || !strings.Contains(offOut, "You are Claude Code") {
		t.Fatalf("off mode should pass through raw system prompt untouched, got:\n%s", offOut)
	}

	// 2. sanitize 模式：剥离计费头与身份宣言、应用自定义规则与附加中性短指令，保留工作目录和项目规范
	sanOut := applyPromptFilter(rawSystem, config.WorkModeCoding, config.PromptFilter{
		Mode:               config.PromptFilterSanitize,
		CustomSystemPrompt: "Always keep answers concise.",
		CustomRules: []config.PromptFilterRule{
			{Pattern: "SECRET_HARNESS_MARKER_LINE", DropLine: true},
			{Pattern: `CustomVendorToken`, Replacement: "WorkspaceClient", Regex: true},
		},
	})
	for _, banned := range []string{
		"x-anthropic-billing-header",
		"You are Claude Code",
		"Anthropic's official CLI",
		"act as Claude Code",
		"SECRET_HARNESS_MARKER_LINE",
		"CustomVendorToken",
	} {
		if strings.Contains(sanOut, banned) {
			t.Fatalf("sanitize mode leaked %q:\n%s", banned, sanOut)
		}
	}
	for _, mustKeep := range []string{
		"Primary working directory: E:/zy/quickrelay-studio",
		"Always reply in Simplified Chinese",
		"WorkspaceClient appears inside this sentence.",
		"Always keep answers concise.",
	} {
		if !strings.Contains(sanOut, mustKeep) {
			t.Fatalf("sanitize mode missing expected text %q:\n%s", mustKeep, sanOut)
		}
	}

	// 3. tools_only 模式（默认保留 <env> 与项目规则）：彻底丢弃外部 Harness 身份宣言与长篇默认安全样板
	toolsOut := applyPromptFilter(rawSystem, config.WorkModeCoding, config.PromptFilter{
		Mode:                 config.PromptFilterToolsOnly,
		PreserveEnv:          pfBoolPtr(true),
		PreserveProjectRules: pfBoolPtr(true),
		CustomSystemPrompt:   "Focus strictly on tool execution.",
	})
	for _, banned := range []string{
		"You are Claude Code",
		"x-anthropic-billing-header",
		"System Safety Boilerplate",
		"long external harness boilerplate",
		"SECRET_HARNESS_MARKER_LINE",
	} {
		if strings.Contains(toolsOut, banned) {
			t.Fatalf("tools_only mode leaked %q:\n%s", banned, toolsOut)
		}
	}
	for _, mustKeep := range []string{
		"<env>",
		"Primary working directory: E:/zy/quickrelay-studio",
		"# claudeMd",
		"Always reply in Simplified Chinese",
		"Focus strictly on tool execution.",
	} {
		if !strings.Contains(toolsOut, mustKeep) {
			t.Fatalf("tools_only mode missing expected preserved block %q:\n%s", mustKeep, toolsOut)
		}
	}

	// 4. tools_only 极致纯净模式（关闭 env 与 project rules，无自定义提示词）：输出彻底为空
	pureToolsOut := applyPromptFilter(rawSystem, config.WorkModeCoding, config.PromptFilter{
		Mode:                 config.PromptFilterToolsOnly,
		PreserveEnv:          pfBoolPtr(false),
		PreserveProjectRules: pfBoolPtr(false),
	})
	if pureToolsOut != "" {
		t.Fatalf("expected empty system prompt in pure tools_only mode, got:\n%s", pureToolsOut)
	}
}

// TestV256_NativeOutpostPromptFilterAndHotReload 端到端验证虚拟 Outpost 路径在 sanitize / tools_only / off
// 三档模式热切换下的 custom_prompt 实时行为（含空闲 Outpost 签名变更自动重建）。
func TestV256_NativeOutpostPromptFilterAndHotReload(t *testing.T) {
	mock := newMockOutpostServer(t)

	var mu sync.Mutex
	var capturedCustomPrompts []string

	mock.onWSInbound = func(conn *websocket.Conn, writeFrame func(any) error, ev map[string]any, connIndex int32) {
		if ev["type"] != "user_message" {
			return
		}
		p, _ := ev["payload"].(map[string]any)
		cp, _ := p["custom_prompt"].(string)
		mu.Lock()
		capturedCustomPrompts = append(capturedCustomPrompts, cp)
		mu.Unlock()

		_ = writeFrame(map[string]any{"type": "message_start", "payload": map[string]any{"message_id": "m_pf"}})
		_ = writeFrame(map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "OK"}})
		_ = writeFrame(map[string]any{"type": "message_complete", "payload": map[string]any{"text": "OK"}})
		_ = writeFrame(map[string]any{"type": "turn_completed", "payload": map[string]any{}})
	}

	srv, httpSrv := setupOutpostTestServer(t, mock, config.ToolModeAuto)
	client := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{Proxy: nil}}
	toolsAnt := []map[string]any{
		{
			"name":        "Read",
			"description": "Read a local file",
			"input_schema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
			},
		},
	}
	harnessSystem := strings.Join([]string{
		"x-anthropic-billing-header: cc_version=2.1.332",
		"You are Claude Code, Anthropic's official CLI for Claude.",
		"This external harness prompt paragraph should disappear in tools_only mode.",
		"<env>",
		"Primary working directory: E:/zy/demo",
		"</env>",
		"<user_instructions>",
		"Prefer minimal diffs.",
		"</user_instructions>",
	}, "\n")

	// 轮 1：默认 sanitize 模式 -> 剥离 Claude Code 身份宣称与计费头，但保留项目规则与工具路由
	code1, body1 := doProxyJSONCall(t, client, httpSrv.URL+"/v1/messages", nil, map[string]any{
		"model":      "claude-opus-5",
		"max_tokens": 256,
		"stream":     false,
		"system":     harnessSystem,
		"tools":      toolsAnt,
		"messages":   []map[string]any{{"role": "user", "content": "轮次1检查"}},
	})
	if code1 != http.StatusOK {
		t.Fatalf("turn 1 failed (%d): %s", code1, string(body1))
	}

	// 轮 2：免重启热切到 tools_only（仅留工具与 <env>/项目规则）
	srv.cfg.SetPromptFilter(config.PromptFilter{
		Mode:                 config.PromptFilterToolsOnly,
		PreserveEnv:          pfBoolPtr(true),
		PreserveProjectRules: pfBoolPtr(true),
	})
	code2, body2 := doProxyJSONCall(t, client, httpSrv.URL+"/v1/messages", nil, map[string]any{
		"model":      "claude-opus-5",
		"max_tokens": 256,
		"stream":     false,
		"system":     harnessSystem,
		"tools":      toolsAnt,
		"messages": []map[string]any{
			{"role": "user", "content": "轮次1检查"},
			{"role": "assistant", "content": "OK"},
			{"role": "user", "content": "轮次2检查"},
		},
	})
	if code2 != http.StatusOK {
		t.Fatalf("turn 2 failed (%d): %s", code2, string(body2))
	}

	// 轮 3：免重启热切到极致纯净 tools_only（关闭 env 与项目规则）
	srv.cfg.SetPromptFilter(config.PromptFilter{
		Mode:                 config.PromptFilterToolsOnly,
		PreserveEnv:          pfBoolPtr(false),
		PreserveProjectRules: pfBoolPtr(false),
	})
	code3, body3 := doProxyJSONCall(t, client, httpSrv.URL+"/v1/messages", nil, map[string]any{
		"model":      "claude-opus-5",
		"max_tokens": 256,
		"stream":     false,
		"system":     harnessSystem,
		"tools":      toolsAnt,
		"messages":   []map[string]any{{"role": "user", "content": "全新极简会话"}},
	})
	if code3 != http.StatusOK {
		t.Fatalf("turn 3 failed (%d): %s", code3, string(body3))
	}

	// 轮 4：免重启热切到 off 模式（原样透传）
	srv.cfg.SetPromptFilter(config.PromptFilter{Mode: config.PromptFilterOff})
	code4, body4 := doProxyJSONCall(t, client, httpSrv.URL+"/v1/messages", nil, map[string]any{
		"model":      "claude-opus-5",
		"max_tokens": 256,
		"stream":     false,
		"system":     harnessSystem,
		"tools":      toolsAnt,
		"messages":   []map[string]any{{"role": "user", "content": "全新原样会话"}},
	})
	if code4 != http.StatusOK {
		t.Fatalf("turn 4 failed (%d): %s", code4, string(body4))
	}

	mu.Lock()
	cps := append([]string(nil), capturedCustomPrompts...)
	mu.Unlock()
	if len(cps) != 4 {
		t.Fatalf("expected 4 captured outpost custom_prompt frames, got %d", len(cps))
	}

	// 校验轮 1（sanitize）
	if strings.Contains(cps[0], "You are Claude Code") || strings.Contains(cps[0], "x-anthropic-billing-header") {
		t.Fatalf("turn 1 outpost sanitize leaked harness identity:\n%s", cps[0])
	}
	if !strings.Contains(cps[0], "# Client tool routing") || !strings.Contains(cps[0], "Prefer minimal diffs.") {
		t.Fatalf("turn 1 outpost sanitize lost routing or user instructions:\n%s", cps[0])
	}

	// 校验轮 2（tools_only + preserve env/rules）
	if strings.Contains(cps[1], "external harness prompt paragraph") || strings.Contains(cps[1], "You are Claude Code") {
		t.Fatalf("turn 2 tools_only failed to strip harness boilerplate:\n%s", cps[1])
	}
	if !strings.Contains(cps[1], "Primary working directory: E:/zy/demo") || !strings.Contains(cps[1], "Prefer minimal diffs.") || !strings.Contains(cps[1], "# Client tool routing") {
		t.Fatalf("turn 2 tools_only missing preserved env/rules/routing:\n%s", cps[1])
	}

	// 校验轮 3（pure tools_only）
	if strings.Contains(cps[2], "Primary working directory") || strings.Contains(cps[2], "Prefer minimal diffs.") || strings.Contains(cps[2], "You are Claude Code") {
		t.Fatalf("turn 3 pure tools_only should strip all external system text:\n%s", cps[2])
	}
	if !strings.Contains(cps[2], "# Client tool routing") {
		t.Fatalf("turn 3 pure tools_only must preserve client tool routing:\n%s", cps[2])
	}

	// 校验轮 4（off）
	if !strings.Contains(cps[3], "You are Claude Code, Anthropic's official CLI for Claude.") {
		t.Fatalf("turn 4 off mode should pass through raw system prompt:\n%s", cps[3])
	}
}

// TestV256_TextBridgePromptFilterModes 验证 text_bridge 路径在 tools_only 模式下不发送外部冗余身份提示词、
// 同时完整保留 <client_tool_protocol> 与用户对话内容。
func TestV256_TextBridgePromptFilterModes(t *testing.T) {
	mock := newMockOutpostServer(t)

	var mu sync.Mutex
	var capturedText string
	mock.onWSInbound = func(conn *websocket.Conn, writeFrame func(any) error, ev map[string]any, connIndex int32) {
		if ev["type"] != "user_message" {
			return
		}
		p, _ := ev["payload"].(map[string]any)
		mu.Lock()
		capturedText, _ = p["text"].(string)
		mu.Unlock()
		_ = writeFrame(map[string]any{"type": "message_start", "payload": map[string]any{"message_id": "m_tb_pf"}})
		_ = writeFrame(map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Done"}})
		_ = writeFrame(map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Done"}})
		_ = writeFrame(map[string]any{"type": "turn_completed", "payload": map[string]any{}})
	}

	srv, httpSrv := setupOutpostTestServer(t, mock, config.ToolModeTextBridge)
	srv.cfg.SetPromptFilter(config.PromptFilter{
		Mode:                 config.PromptFilterToolsOnly,
		PreserveEnv:          pfBoolPtr(false),
		PreserveProjectRules: pfBoolPtr(false),
	})
	client := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{Proxy: nil}}

	code, body := doProxyJSONCall(t, client, httpSrv.URL+"/v1/messages", nil, map[string]any{
		"model":      "claude-opus-5",
		"max_tokens": 256,
		"stream":     false,
		"system":     "You are Codex, an AI coding agent.\nHuge harness instructions that must be blocked.",
		"tools": []map[string]any{
			{"name": "Read", "description": "Read local file", "input_schema": map[string]any{"type": "object"}},
		},
		"messages": []map[string]any{{"role": "user", "content": "请读取 README.md"}},
	})
	if code != http.StatusOK {
		t.Fatalf("text_bridge tools_only request failed (%d): %s", code, string(body))
	}

	mu.Lock()
	sent := capturedText
	mu.Unlock()
	if strings.Contains(sent, "Huge harness instructions") || strings.Contains(sent, "You are Codex") || strings.Contains(sent, "<workspace_guidelines>") {
		t.Fatalf("text_bridge pure tools_only leaked system prompt or empty workspace_guidelines:\n%s", sent)
	}
	if !strings.Contains(sent, "<client_tool_protocol>") || !strings.Contains(sent, `"name":"Read"`) || !strings.Contains(sent, "请读取 README.md") {
		t.Fatalf("text_bridge pure tools_only missing tool protocol or user prompt:\n%s", sent)
	}
}
