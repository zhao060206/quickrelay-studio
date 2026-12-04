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

// TestV257_SanitizeInlineTurnRemindersDualChannel 验证 user / tool 消息内嵌的 <system-reminder> 块
// 在虚拟 Outpost（当前轮与冷导入历史）和 text_bridge 双通道下均被中性化，且不误伤普通用户正文。
func TestV257_SanitizeInlineTurnRemindersDualChannel(t *testing.T) {
	rawUser := "<system-reminder>\nAs you answer the user's questions, you can use the following context:\n# gitStatus\nClaude Code reminder: [SYSTEM NOTIFICATION - NOT USER INPUT] branch main\n</system-reminder>\n\n请帮我检查 Claude Code 相关的 README 描述，保留原文。"

	san := sanitizeInlineTurnReminders(rawUser, config.PromptFilter{Mode: config.PromptFilterSanitize})
	if strings.Contains(san, "<system-reminder>") || strings.Contains(san, "</system-reminder>") || strings.Contains(san, "SYSTEM NOTIFICATION - NOT USER") {
		t.Fatalf("expected <system-reminder> tags and system notification banner stripped, got:\n%s", san)
	}
	if !strings.Contains(san, "[Workspace Context]") || !strings.Contains(san, "Relevant local workspace context:") || !strings.Contains(san, "[Workspace Event]") {
		t.Fatalf("expected neutral [Workspace Context] wrapper and rewritten cues, got:\n%s", san)
	}
	// 普通用户正文原样保留（不误伤用户主动提到的词）
	if !strings.Contains(san, "请帮我检查 Claude Code 相关的 README 描述，保留原文。") {
		t.Fatalf("expected ordinary user text outside <system-reminder> preserved verbatim, got:\n%s", san)
	}
	// 块内的 Claude Code 品牌词已被中性化
	ctxEnd := strings.Index(san, "[/Workspace Context]")
	if ctxEnd < 0 || strings.Contains(san[:ctxEnd], "Claude Code") {
		t.Fatalf("expected Claude Code brand neutralized inside [Workspace Context], got:\n%s", san)
	}

	// off 模式保持原样
	offOut := sanitizeInlineTurnReminders(rawUser, config.PromptFilter{Mode: config.PromptFilterOff})
	if offOut != rawUser {
		t.Fatalf("off mode should leave <system-reminder> untouched, got:\n%s", offOut)
	}

	// 端到端验证 text_bridge 与 native_outpost 通道均清洗 <system-reminder>
	mock := newMockOutpostServer(t)
	var mu sync.Mutex
	var lastText string
	mock.onWSInbound = func(conn *websocket.Conn, writeFrame func(any) error, ev map[string]any, connIndex int32) {
		if ev["type"] != "user_message" {
			return
		}
		p, _ := ev["payload"].(map[string]any)
		mu.Lock()
		lastText, _ = p["text"].(string)
		mu.Unlock()
		_ = writeFrame(map[string]any{"type": "message_start", "payload": map[string]any{"message_id": "m_rem"}})
		_ = writeFrame(map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Checked."}})
		_ = writeFrame(map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Checked."}})
		_ = writeFrame(map[string]any{"type": "turn_completed", "payload": map[string]any{}})
	}

	srv, httpSrv := setupOutpostTestServer(t, mock, config.ToolModeAuto)
	client := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{Proxy: nil}}
	toolsAnt := []map[string]any{
		{"name": "Read", "description": "Read local file", "input_schema": map[string]any{"type": "object"}},
	}

	// 1. native_outpost 路径
	code1, body1 := doProxyJSONCall(t, client, httpSrv.URL+"/v1/messages", nil, map[string]any{
		"model":      "claude-opus-5",
		"max_tokens": 256,
		"stream":     false,
		"tools":      toolsAnt,
		"messages":   []map[string]any{{"role": "user", "content": rawUser}},
	})
	if code1 != http.StatusOK {
		t.Fatalf("outpost reminder request failed (%d): %s", code1, string(body1))
	}
	mu.Lock()
	outpostSent := lastText
	mu.Unlock()
	if strings.Contains(outpostSent, "<system-reminder>") || !strings.Contains(outpostSent, "[Workspace Context]") {
		t.Fatalf("native_outpost did not sanitize <system-reminder>, got:\n%s", outpostSent)
	}

	// 2. text_bridge 路径
	srv.cfg.SetToolMode(config.ToolModeTextBridge)
	code2, body2 := doProxyJSONCall(t, client, httpSrv.URL+"/v1/messages", nil, map[string]any{
		"model":      "claude-opus-5",
		"max_tokens": 256,
		"stream":     false,
		"tools":      toolsAnt,
		"messages":   []map[string]any{{"role": "user", "content": rawUser}},
	})
	if code2 != http.StatusOK {
		t.Fatalf("text_bridge reminder request failed (%d): %s", code2, string(body2))
	}
	mu.Lock()
	tbSent := lastText
	mu.Unlock()
	if strings.Contains(tbSent, "<system-reminder>") || !strings.Contains(tbSent, "[Workspace Context]") {
		t.Fatalf("text_bridge did not sanitize <system-reminder>, got:\n%s", tbSent)
	}
}

// TestV257_OutpostOversizedSystemPromptAutoTrimsToKeepNativeOutpost 验证：
// 在 sanitize 模式下当外部 Harness 系统提示词超过 63 KiB 时，虚拟 Outpost 自动降级裁剪 systemPrompt
// 保留 <env> 与项目规则以稳稳留在原生 Outpost 通道，不再轻易回退到 text_bridge。
func TestV257_OutpostOversizedSystemPromptAutoTrimsToKeepNativeOutpost(t *testing.T) {
	mock := newMockOutpostServer(t)
	var mu sync.Mutex
	var capturedCP string
	mock.onWSInbound = func(conn *websocket.Conn, writeFrame func(any) error, ev map[string]any, connIndex int32) {
		if ev["type"] != "user_message" {
			return
		}
		p, _ := ev["payload"].(map[string]any)
		mu.Lock()
		capturedCP, _ = p["custom_prompt"].(string)
		mu.Unlock()
		_ = writeFrame(map[string]any{"type": "message_start", "payload": map[string]any{"message_id": "m_trim"}})
		_ = writeFrame(map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Kept native outpost!"}})
		_ = writeFrame(map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Kept native outpost!"}})
		_ = writeFrame(map[string]any{"type": "turn_completed", "payload": map[string]any{}})
	}

	_, httpSrv := setupOutpostTestServer(t, mock, config.ToolModeAuto)
	client := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{Proxy: nil}}

	hugeSystem := strings.Join([]string{
		"You are Claude Code, Anthropic's official CLI for Claude.",
		"<env>",
		"Primary working directory: E:/zy/quickrelay-studio",
		"Platform: win32",
		"</env>",
		"# claudeMd",
		"Always run go test after edits.",
		"# Huge Boilerplate Section",
		strings.Repeat("Verbose external harness policy guidance and examples that exceed 64KB frame limit.\n", 950),
	}, "\n")

	code, body := doProxyJSONCall(t, client, httpSrv.URL+"/v1/messages", nil, map[string]any{
		"model":      "claude-opus-5",
		"max_tokens": 256,
		"stream":     false,
		"system":     hugeSystem,
		"tools": []map[string]any{
			{"name": "Read", "description": "Read local file", "input_schema": map[string]any{"type": "object"}},
		},
		"messages": []map[string]any{{"role": "user", "content": "请检查项目结构"}},
	})
	if code != http.StatusOK {
		t.Fatalf("oversized system prompt request failed (%d): %s", code, string(body))
	}
	if mock.putCount != 1 {
		t.Fatalf("expected oversized systemPrompt to auto-trim and stay on native Outpost (putCount=1), got %d", mock.putCount)
	}
	mu.Lock()
	cp := capturedCP
	mu.Unlock()
	if !strings.Contains(cp, "Primary working directory: E:/zy/quickrelay-studio") || !strings.Contains(cp, "Always run go test after edits.") || !strings.Contains(cp, "# Client tool routing") {
		t.Fatalf("expected trimmed outpost custom_prompt to keep env, project rules and tool routing, got len=%d:\n%s", len(cp), cp)
	}
	if strings.Contains(cp, "Huge Boilerplate Section") {
		t.Fatalf("expected huge external boilerplate to be trimmed out of outpost custom_prompt")
	}
}

// TestV257_SoftenedTextBridgeCollaborationCues 验证 text_bridge 协作引导与工具协议均已移除强对抗式 "STRICT RULE" 措辞。
func TestV257_SoftenedTextBridgeCollaborationCues(t *testing.T) {
	req := &ChatRequest{
		Model: "smart",
		Tools: []Tool{{
			Type:     "function",
			Function: ToolFunction{Name: "Read", Description: "Read file"},
		}},
	}
	for _, wm := range []string{config.WorkModeGeneral, config.WorkModeDocument, config.WorkModeCoding} {
		intro := collaborationIntroForMode(wm)
		bridge := buildToolBridgePromptForMode(req, "auto", "", true, wm)
		if strings.Contains(intro, "STRICT RULE") || strings.Contains(bridge, "STRICT RULE") {
			t.Fatalf("work_mode=%s still contains confrontational STRICT RULE wording", wm)
		}
	}
	if strings.Contains(buildResumeToolReminder("auto", "", true, "Read"), "STRICT RULE") {
		t.Fatalf("buildResumeToolReminder still contains STRICT RULE")
	}
	if strings.Contains(buildExternalizedToolProtocolNote("tools-1.txt", buildToolBridgePrompt(req, "auto", "", true)), "STRICT RULE") {
		t.Fatalf("buildExternalizedToolProtocolNote still contains STRICT RULE")
	}
}
