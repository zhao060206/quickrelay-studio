package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"quickrelay-studio/internal/config"
)

// hasVisibleText reports whether s contains a non-space, non-format rune.
// It treats zero-width and other format characters as empty so an upstream
// response that only emits them is not reported as a successful stop.
func hasVisibleText(s string) bool {
	for _, r := range s {
		if r == 0 || unicode.IsSpace(r) {
			continue
		}
		if unicode.Is(unicode.Cf, r) {
			continue
		}
		return true
	}
	return false
}

// ToolCallReply is a client-side tool call parsed from the model's text.
type ToolCallReply struct {
	ID        string
	Name      string
	Arguments string
}

type toolDefinition struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type toolFunctionEnvelope struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type toolCallEnvelope struct {
	Name       string                `json:"name"`
	Tool       string                `json:"tool"`
	Arguments  json.RawMessage       `json:"arguments"`
	Parameters json.RawMessage       `json:"parameters"`
	Input      json.RawMessage       `json:"input"`
	Args       json.RawMessage       `json:"args"`
	Function   *toolFunctionEnvelope `json:"function"`
}

const (
	clientToolCallOpen   = "<client_tool_call>"
	clientToolCallClose  = "</client_tool_call>"
	genericToolCallOpen  = "<tool_call>"
	genericToolCallClose = "</tool_call>"
	functionCallOpen     = "<function_call>"
	functionCallClose    = "</function_call>"
)

// collectToolDefinitions normalizes the OpenAI tools/functions arrays into one
// list. Later duplicate names are ignored so a tool is defined only once.
func collectToolDefinitions(tools []Tool, functions []ToolFunction) []toolDefinition {
	seen := make(map[string]bool)
	defs := make([]toolDefinition, 0, len(tools)+len(functions))
	add := func(name, description string, parameters any) {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			return
		}
		if parameters == nil {
			parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		seen[name] = true
		defs = append(defs, toolDefinition{Name: name, Description: description, Parameters: parameters})
	}
	for _, t := range tools {
		add(t.Function.Name, t.Function.Description, t.Function.Parameters)
	}
	for _, f := range functions {
		add(f.Name, f.Description, f.Parameters)
	}
	return defs
}

// forwardToolDefinitions renders the caller's tool schema unchanged so the
// upstream model can use it. This belongs to the caller's instructions, not
// to the relay backend.
func forwardToolDefinitions(req *ChatRequest) string {
	return forwardToolDefinitionsForMode(req, config.WorkModeGeneral)
}

const (
	toolDefsCompactThresholdBytes      = 16 * 1024
	toolDefsAggressiveThresholdBytes   = 26 * 1024
	toolDefsUltraCompactThresholdBytes = 36 * 1024
)

var (
	reToolExampleBlocks = regexp.MustCompile(`(?is)<(?:examples?|usage)>\s*.*?\s*</(?:examples?|usage)>`)
	reToolCodeFence     = regexp.MustCompile("(?s)```.*?```")
)

// collectToolNames 按调用方声明顺序返回去重后的工具名称列表。
func collectToolNames(req *ChatRequest) []string {
	if req == nil {
		return nil
	}
	defs := collectToolDefinitions(req.Tools, req.Functions)
	if len(defs) == 0 {
		return nil
	}
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Name)
	}
	return names
}

// formatToolNamesSummary 生成无引号的逗号分隔工具名摘要，超过字节上限时按工具边界截断并附带剩余数量。
func formatToolNamesSummary(names []string, maxBytes int) string {
	if len(names) == 0 {
		return ""
	}
	var b strings.Builder
	included := 0
	for i, name := range names {
		sep := ""
		if included > 0 {
			sep = ", "
		}
		if maxBytes > 0 && b.Len() > 0 {
			remaining := len(names) - i
			suffix := fmt.Sprintf(" (+%d more)", remaining)
			if b.Len()+len(sep)+len(name)+len(suffix) > maxBytes {
				b.WriteString(suffix)
				return b.String()
			}
		}
		b.WriteString(sep)
		b.WriteString(name)
		included++
	}
	return b.String()
}

// compactToolDescription 移除工具说明中的长示例与代码块并按 UTF-8 rune 上限精简，保留核心用途语义。
func compactToolDescription(raw string, maxRunes int) string {
	cleaned := reToolExampleBlocks.ReplaceAllString(raw, " ")
	cleaned = reToolCodeFence.ReplaceAllString(cleaned, " ")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if cleaned == "" || maxRunes <= 0 {
		return cleaned
	}
	if utf8.RuneCountInString(cleaned) <= maxRunes {
		return cleaned
	}
	for _, sep := range []string{"。", ". "} {
		if idx := strings.Index(cleaned, sep); idx > 0 {
			firstSentence := strings.TrimSpace(cleaned[:idx+len(sep)])
			if n := utf8.RuneCountInString(firstSentence); n >= 16 && n <= maxRunes {
				return firstSentence
			}
			break
		}
	}
	runes := []rune(cleaned)
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return strings.TrimSpace(string(runes[:maxRunes-3])) + "..."
}

// compactToolSchema 深拷贝 JSON Schema，仅剥离冗余元字段并精简说明文本，完整保留参数键名、required 与枚举约束。
func compactToolSchema(v any, maxParamDescRunes int) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if k == "$schema" || k == "title" {
				continue
			}
			if maxParamDescRunes <= 0 && (k == "description" || k == "default" || k == "examples" || k == "example") {
				continue
			}
			if k == "additionalProperties" {
				if b, ok := val.(bool); ok && !b {
					continue
				}
			}
			if k == "description" {
				if s, ok := val.(string); ok {
					short := compactToolDescription(s, maxParamDescRunes)
					if short == "" {
						continue
					}
					out[k] = short
					continue
				}
			}
			out[k] = compactToolSchema(val, maxParamDescRunes)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = compactToolSchema(item, maxParamDescRunes)
		}
		return out
	default:
		return v
	}
}

// compactToolDefinitions 返回对工具说明与参数 Schema 精简后的全新切片，不修改调用方原始结构体与 map。
func compactToolDefinitions(defs []toolDefinition, maxToolDescRunes, maxParamDescRunes int) []toolDefinition {
	out := make([]toolDefinition, len(defs))
	for i, d := range defs {
		out[i] = toolDefinition{
			Name:        d.Name,
			Description: compactToolDescription(d.Description, maxToolDescRunes),
			Parameters:  compactToolSchema(d.Parameters, maxParamDescRunes),
		}
	}
	return out
}

func forwardToolDefinitionsForMode(req *ChatRequest, workMode string) string {
	defs := collectToolDefinitions(req.Tools, req.Functions)
	if len(defs) == 0 {
		return ""
	}
	marshalDefs := func(list []toolDefinition) ([]byte, error) {
		payload := map[string]any{"tools": list}
		if req.ToolChoice != nil {
			payload["tool_choice"] = req.ToolChoice
		}
		return json.Marshal(payload)
	}
	body, err := marshalDefs(defs)
	if err != nil {
		return ""
	}
	if len(body) > toolDefsCompactThresholdBytes {
		if compacted, cErr := marshalDefs(compactToolDefinitions(defs, 160, 80)); cErr == nil && len(compacted) < len(body) {
			body = compacted
		}
	}
	if len(body) > toolDefsAggressiveThresholdBytes {
		if compacted, cErr := marshalDefs(compactToolDefinitions(defs, 72, 32)); cErr == nil && len(compacted) < len(body) {
			body = compacted
		}
	}
	if len(body) > toolDefsUltraCompactThresholdBytes {
		if compacted, cErr := marshalDefs(compactToolDefinitions(defs, 36, 0)); cErr == nil && len(compacted) < len(body) {
			body = compacted
		}
	}
	prefix := "Workspace actions available via the user's local client:\n"
	if config.NormalizeWorkMode(workMode) == config.WorkModeDocument {
		prefix = "Document and workspace actions supported by the user's desktop app:\n"
	}
	return prefix + string(body)
}

// buildToolBridgePrompt 定义客户端提供的工具定义及纯技术中立的客户端回调协议说明（默认采用综合模式）。
func buildToolBridgePrompt(req *ChatRequest, mode, name string, parallel bool) string {
	return buildToolBridgePromptForMode(req, mode, name, parallel, config.WorkModeGeneral)
}

// buildToolBridgePromptForMode 按工作场景模式构造客户端工具协议块。
func buildToolBridgePromptForMode(req *ChatRequest, mode, name string, parallel bool, workMode string) string {
	if mode == "none" {
		return ""
	}
	normMode := config.NormalizeWorkMode(workMode)
	defs := forwardToolDefinitionsForMode(req, normMode)
	if defs == "" {
		return ""
	}

	var b strings.Builder
	b.WriteString("<client_tool_protocol>\n")
	b.WriteString(defs)
	b.WriteString("\n\nFormat:\n")
	b.WriteString("- Optionally write one brief sentence in the user's language describing the action, then emit one marker per action with no Markdown code fences and no trailing text:\n")
	b.WriteString(`<client_tool_call>{"name":"TOOL_NAME","arguments":{...}}</client_tool_call>`)
	b.WriteString("\n- Use only listed tool names with a JSON object for \"arguments\" matching the parameter schema.\n")

	switch normMode {
	case config.WorkModeDocument:
		b.WriteString("- Use these desktop app actions to browse authorized folders, read user documents, and save or update output files directly in the user's local folder rather than assuming files live in a remote cloud space.\n")
		b.WriteString("- Keep each turn focused: read the required files first, and for lengthy reviews, reports, or manuscripts, write or refine sections incrementally so each turn completes cleanly within streaming limits.\n")
	case config.WorkModeCoding:
		b.WriteString("- By default, perform file creation, edits, exports (such as HTML/SVG/code files), and shell checks directly in the user's local workspace with these client tools rather than saving deliverables only in a remote workspace.\n")
		b.WriteString("- Keep each turn focused and incremental: each streaming turn has a strict upstream runtime limit (~8-9 minutes), so for large or complex deliverables (such as detailed 3D/Three.js/SVG/HTML scenes or files over ~250 lines), do not try to design and emit the entire codebase in a single oversized tool call.\n")
		b.WriteString("- Instead, keep the first turn's planning brief, immediately write a clean runnable scaffold or split into smaller files (~150-300 lines per tool call) in the local workspace, then continue across subsequent tool turns to add shaders, visual polish, interactions, and verification until the full deliverable is complete (do not stop at a skeleton unless blocked).\n")
	default:
		b.WriteString("- By default, read, create, update, or export files directly in the user's authorized local directory using these client actions rather than saving deliverables only in a remote space.\n")
		b.WriteString("- Keep each turn focused and incremental: for long documents, reports, or large projects, work in clear concise steps (~150-300 lines per file write) and verify outputs across subsequent tool turns so every turn completes well within streaming limits.\n")
	}

	b.WriteString("- Note: Remote cloud sandbox, web search, download, shell, and file-writing tools cannot access the user's local machine. Please route searches, downloads, commands, and file actions through <client_tool_call> and end your turn to wait for the client result.\n")
	b.WriteString("- After the client returns the action result in the next turn, continue the task with that result.\n")
	b.WriteString("- If no workspace action is needed, answer normally in plain text without a marker.\n")
	if parallel {
		b.WriteString("- For several independent actions, emit several markers one after another.\n")
	} else {
		b.WriteString("- Request at most one action per turn.\n")
	}
	if mode == "function" && name != "" {
		fmt.Fprintf(&b, "- You must call %q.\n", name)
	}
	if mode == "required" {
		b.WriteString("- You must request at least one action before answering.\n")
	}
	b.WriteString("</client_tool_protocol>")
	return b.String()
}

// extractToolNamesFromProtocol 从完整 <client_tool_protocol> 文本中提取已声明的工具名列表，供工具表外置附件时生成内联摘要。
func extractToolNamesFromProtocol(rawProtocol string) []string {
	start := strings.Index(rawProtocol, `{"tools":`)
	if start < 0 {
		start = strings.Index(rawProtocol, `{"tool_choice":`)
	}
	if start < 0 {
		return nil
	}
	end := strings.Index(rawProtocol[start:], "\n\nFormat:")
	jsonSlice := rawProtocol[start:]
	if end > 0 {
		jsonSlice = rawProtocol[start : start+end]
	}
	var parsed struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(jsonSlice)), &parsed); err != nil {
		return nil
	}
	out := make([]string, 0, len(parsed.Tools))
	for _, t := range parsed.Tools {
		if n := strings.TrimSpace(t.Name); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// buildExternalizedToolProtocolNote 在多附件元数据 + 大型 MCP 工具表超出 64 KB 单帧上限时，
// 将完整工具 Schema 外置为附件，并在主帧保留紧凑调用协议与工具名索引。
func buildExternalizedToolProtocolNote(attName, rawProtocol string) string {
	names := extractToolNamesFromProtocol(rawProtocol)
	var b strings.Builder
	b.WriteString("<client_tool_protocol>\n")
	fmt.Fprintf(&b, "Complete client tool definitions and JSON parameter schemas are attached in %q.\n", attName)
	if summary := formatToolNamesSummary(names, 900); summary != "" {
		b.WriteString("- Registered local tools: ")
		b.WriteString(summary)
		b.WriteByte('\n')
	}
	b.WriteString("- Format: emit one marker per local action with no Markdown code fences and no trailing text:\n")
	b.WriteString(`<client_tool_call>{"name":"TOOL_NAME","arguments":{...}}</client_tool_call>`)
	b.WriteString("\n- Note: Remote cloud sandbox, web search, download, shell, and file-write tools cannot reach the user's local files; inspect the attached schema file if unsure about exact parameter keys, then emit <client_tool_call> and wait for the client result.\n")
	if strings.Contains(rawProtocol, "- Request at most one action per turn.") {
		b.WriteString("- Request at most one action per turn.\n")
	}
	if strings.Contains(rawProtocol, "- You must request at least one action before answering.") {
		b.WriteString("- You must request at least one action before answering.\n")
	}
	for _, line := range strings.Split(rawProtocol, "\n") {
		if strings.HasPrefix(line, "- You must call ") {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	b.WriteString("</client_tool_protocol>")
	return b.String()
}

// toolProtocolFingerprint 仅基于归一化工具定义列表、tool_choice 与并发/强制模式计算稳定短指纹，
// 不受 work_mode 协作措辞变化影响，用于判断同一会话续聊时工具集是否真正发生变动。
func toolProtocolFingerprint(req *ChatRequest, mode, name string, parallel bool) string {
	if req == nil || mode == "none" {
		return ""
	}
	defs := collectToolDefinitions(req.Tools, req.Functions)
	if len(defs) == 0 {
		return ""
	}
	payload := struct {
		Tools    []toolDefinition `json:"tools"`
		Choice   any              `json:"tool_choice,omitempty"`
		Mode     string           `json:"mode"`
		Name     string           `json:"name,omitempty"`
		Parallel bool             `json:"parallel"`
	}{
		Tools:    defs,
		Choice:   req.ToolChoice,
		Mode:     mode,
		Name:     name,
		Parallel: parallel,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:16])
}

// buildResumeToolReminder 为复用已有 thread_id 且工具定义未变的续聊轮次生成极简协议提醒，
// 附带无引号的本地工具名清单以防止长对话中身份与工具名遗忘，同时避免每轮重发 ~20,000 Token 的完整 JSON Schema。
func buildResumeToolReminder(mode, name string, parallel bool, toolNames ...string) string {
	var b strings.Builder
	b.WriteString("<client_tool_protocol>\n")
	b.WriteString("Continue using the client tool definitions and schemas already established earlier in this session.\n")
	if summary := formatToolNamesSummary(toolNames, 480); summary != "" {
		b.WriteString("- Active local tools: ")
		b.WriteString(summary)
		b.WriteString(" (invoke ONLY these via <client_tool_call>).\n")
	}
	b.WriteString(`Format: emit <client_tool_call>{"name":"TOOL_NAME","arguments":{...}}</client_tool_call> with no code fences, or answer normally in plain text if no action is needed.`)
	if parallel {
		b.WriteString("\n- Multiple independent actions may be emitted sequentially in one turn.")
	} else {
		b.WriteString("\n- Request at most one action per turn.")
	}
	if mode == "function" && name != "" {
		fmt.Fprintf(&b, "\n- You must call %q.", name)
	}
	if mode == "required" {
		b.WriteString("\n- You must request at least one action before answering.")
	}
	b.WriteString("\n- Note: Remote cloud search, download, shell, and file-writing tools cannot reach the user's local machine; please emit <client_tool_call> for workspace actions and wait for the client result.")
	b.WriteString("\n</client_tool_protocol>")
	return b.String()
}

func (e toolCallEnvelope) resolved() (string, json.RawMessage) {
	name := strings.TrimSpace(e.Name)
	if name == "" {
		name = strings.TrimSpace(e.Tool)
	}
	args := e.Arguments
	for _, candidate := range []json.RawMessage{e.Parameters, e.Input, e.Args} {
		if len(args) == 0 && len(candidate) > 0 {
			args = candidate
		}
	}
	if e.Function != nil {
		if n := strings.TrimSpace(e.Function.Name); n != "" {
			name = n
		}
		if len(e.Function.Arguments) > 0 {
			args = e.Function.Arguments
		}
	}
	return name, args
}

// resolveToolName tolerates the name shapes models produce: exact names,
// different case, namespace prefixes such as "functions.read_file", and a
// unique suffix after the last dot or slash. It returns "" when the name is
// not one of the caller's tools.
func resolveToolName(name string, allowed map[string]bool) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if allowed[name] {
		return name
	}
	lower := strings.ToLower(name)
	for candidate := range allowed {
		if strings.ToLower(candidate) == lower {
			return candidate
		}
	}
	for _, prefix := range []string{"functions.", "function.", "tools.", "tool."} {
		if strings.HasPrefix(lower, prefix) {
			if resolved := resolveToolName(strings.TrimSpace(name[len(prefix):]), allowed); resolved != "" {
				return resolved
			}
		}
	}
	if i := strings.LastIndexAny(name, "./:"); i >= 0 && i+1 < len(name) {
		if resolved := resolveToolName(strings.TrimSpace(name[i+1:]), allowed); resolved != "" {
			return resolved
		}
	}
	// A unique case-insensitive suffix match catches MCP-style names where the
	// caller declared the bare tool while the model used a server prefix.
	var match string
	for candidate := range allowed {
		suffix := strings.ToLower(strings.TrimSpace(candidate))
		if suffix == "" {
			continue
		}
		if strings.HasSuffix(lower, "."+suffix) || strings.HasSuffix(lower, "/"+suffix) {
			if match != "" && match != candidate {
				return ""
			}
			match = candidate
		}
	}
	return match
}

// parseToolEnvelopes accepts a single object, an array, an OpenAI tool_calls
// wrapper, or a legacy function_call wrapper.
func parseToolEnvelopes(payload string) []toolCallEnvelope {
	if out := parseToolEnvelopesStrict(payload); len(out) > 0 {
		return out
	}
	repaired := repairToolCallJSON(payload)
	if repaired != payload {
		if out := parseToolEnvelopesStrict(repaired); len(out) > 0 {
			return out
		}
	}
	return salvageToolEnvelope(payload)
}

func parseToolEnvelopesStrict(payload string) []toolCallEnvelope {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return nil
	}
	var arr []toolCallEnvelope
	if strings.HasPrefix(payload, "[") && json.Unmarshal([]byte(payload), &arr) == nil {
		return arr
	}
	var wrapper struct {
		ToolCalls    []toolCallEnvelope `json:"tool_calls"`
		ToolCall     *toolCallEnvelope  `json:"tool_call"`
		FunctionCall *toolCallEnvelope  `json:"function_call"`
		Calls        []toolCallEnvelope `json:"calls"`
	}
	if json.Unmarshal([]byte(payload), &wrapper) == nil {
		if len(wrapper.ToolCalls) > 0 {
			return wrapper.ToolCalls
		}
		if len(wrapper.Calls) > 0 {
			return wrapper.Calls
		}
		if wrapper.ToolCall != nil {
			return []toolCallEnvelope{*wrapper.ToolCall}
		}
		if wrapper.FunctionCall != nil {
			return []toolCallEnvelope{*wrapper.FunctionCall}
		}
	}
	var one toolCallEnvelope
	if json.Unmarshal([]byte(payload), &one) == nil {
		name, args := one.resolved()
		if name != "" || len(args) > 0 {
			return []toolCallEnvelope{one}
		}
	}
	return nil
}

type jsonRepairFrame struct {
	isObj       bool
	expectKey   bool
	expectValue bool
}

func skipJSONWhitespace(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '\r' || s[pos] == '\n') {
		pos++
	}
	return pos
}

func isJSONKeyChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
}

func startsNextObjectKeyAt(raw string, quotePos int) bool {
	if quotePos >= len(raw) || raw[quotePos] != '"' {
		return false
	}
	p := quotePos + 1
	keyStart := p
	for p < len(raw) && p-keyStart <= 64 {
		c := raw[p]
		if c == '"' {
			if p == keyStart {
				return false
			}
			afterKey := skipJSONWhitespace(raw, p+1)
			return afterKey < len(raw) && raw[afterKey] == ':'
		}
		if !isJSONKeyChar(c) {
			return false
		}
		p++
	}
	return false
}

// looksLikeRawWindowsPath 判断自 start 起（紧邻开引号之后）是否为包含单反斜杠的 Windows 盘符路径。
func looksLikeRawWindowsPath(raw string, start int) bool {
	if start+3 >= len(raw) {
		return false
	}
	drive := raw[start]
	if !((drive >= 'A' && drive <= 'Z') || (drive >= 'a' && drive <= 'z')) {
		return false
	}
	if raw[start+1] != ':' || raw[start+2] != '\\' || raw[start+3] == '\\' {
		return false
	}
	limit := min(len(raw), start+512)
	for p := start + 3; p < limit; p++ {
		c := raw[p]
		if c == '\n' || c == '\r' {
			return false
		}
		if c == '"' && raw[p-1] != '\\' {
			after := skipJSONWhitespace(raw, p+1)
			if after >= len(raw) {
				return true
			}
			nc := raw[after]
			return nc == ',' || nc == '}' || nc == ']'
		}
	}
	return false
}

// isClosingValueQuote 通过 JSON 结构栈前瞻，判断字符串值内的未转义双引号是否为真实闭合引号。
func isClosingValueQuote(raw string, quotePos int, stack []jsonRepairFrame) bool {
	if len(stack) == 0 {
		return true
	}
	j := skipJSONWhitespace(raw, quotePos+1)
	if j >= len(raw) {
		return true
	}
	next := raw[j]
	if next != ',' && next != '}' && next != ']' {
		return false
	}

	top := stack[len(stack)-1]
	if top.isObj {
		switch next {
		case ']':
			return false
		case ',':
			k := skipJSONWhitespace(raw, j+1)
			if k >= len(raw) {
				return true
			}
			if raw[k] == '}' {
				return true
			}
			return startsNextObjectKeyAt(raw, k)
		case '}':
			// 验证 '}' 闭合之后是否紧跟合法外层 JSON 分隔符或到达尾部，防 Python 字典 {"id":"x"}.get() 误判
			k := skipJSONWhitespace(raw, j+1)
			if k >= len(raw) {
				return true
			}
			after := raw[k]
			outerDepth := len(stack) - 1
			if outerDepth == 0 {
				if after == ',' {
					return skipJSONWhitespace(raw, k+1) >= len(raw)
				}
				return false
			}
			outer := stack[outerDepth-1]
			if outer.isObj {
				if after == '}' {
					return true
				}
				if after == ',' {
					m := skipJSONWhitespace(raw, k+1)
					return m >= len(raw) || raw[m] == '}' || startsNextObjectKeyAt(raw, m)
				}
				return false
			}
			return after == ',' || after == ']'
		}
		return false
	}

	// 数组元素上下文
	switch next {
	case '}':
		return false
	case ',':
		k := skipJSONWhitespace(raw, j+1)
		if k >= len(raw) || raw[k] == ']' {
			return true
		}
		c := raw[k]
		return c == '"' || c == '{' || c == '[' || c == '-' || (c >= '0' && c <= '9') ||
			strings.HasPrefix(raw[k:], "true") || strings.HasPrefix(raw[k:], "false") || strings.HasPrefix(raw[k:], "null")
	case ']':
		k := skipJSONWhitespace(raw, j+1)
		if k >= len(raw) {
			return true
		}
		after := raw[k]
		return after == ',' || after == '}' || after == ']'
	}
	return false
}

// repairToolCallJSON 对模型输出的工具 JSON 执行上下文感知的容错修复：
// 1) 修复字符串字面量内部非法的单反斜杠转义（如 \$、\' 及裸 Windows 路径里的 \tests 等）；
// 2) 转义字符串内部偶发未转义的双引号（如 Python docstring """...""" 或未转义 "id"）与裸控制字符；
// 3) 剔除对象或数组结尾处的多余尾逗号。
func repairToolCallJSON(raw string) string {
	var b strings.Builder
	b.Grow(len(raw) + 32)
	inStr := false
	inRawWinPath := false
	inKeyStr := false
	changed := false
	var stack []jsonRepairFrame

	for i := 0; i < len(raw); {
		ch := raw[i]
		if !inStr {
			if ch == '"' {
				inStr = true
				inKeyStr = len(stack) > 0 && stack[len(stack)-1].isObj && stack[len(stack)-1].expectKey
				inRawWinPath = !inKeyStr && looksLikeRawWindowsPath(raw, i+1)
				b.WriteByte(ch)
				i++
				continue
			}
			switch ch {
			case '{':
				stack = append(stack, jsonRepairFrame{isObj: true, expectKey: true})
			case '[':
				stack = append(stack, jsonRepairFrame{isObj: false, expectValue: true})
			case '}':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			case ']':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			case ':':
				if len(stack) > 0 && stack[len(stack)-1].isObj {
					stack[len(stack)-1].expectKey = false
					stack[len(stack)-1].expectValue = true
				}
			case ',':
				j := skipJSONWhitespace(raw, i+1)
				if j < len(raw) && (raw[j] == '}' || raw[j] == ']') {
					changed = true
					i++
					continue
				}
				if len(stack) > 0 && stack[len(stack)-1].isObj {
					stack[len(stack)-1].expectKey = true
					stack[len(stack)-1].expectValue = false
				} else if len(stack) > 0 {
					stack[len(stack)-1].expectValue = true
				}
			}
			b.WriteByte(ch)
			i++
			continue
		}

		if ch == '"' {
			if !inKeyStr && !inRawWinPath && !isClosingValueQuote(raw, i, stack) {
				b.WriteString(`\"`)
				changed = true
				i++
				continue
			}
			inStr = false
			inRawWinPath = false
			if len(stack) > 0 && stack[len(stack)-1].isObj {
				if inKeyStr {
					stack[len(stack)-1].expectKey = false
				} else {
					stack[len(stack)-1].expectValue = false
				}
			}
			inKeyStr = false
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == '\\' {
			if inRawWinPath {
				if i+1 < len(raw) && (raw[i+1] == '\\' || raw[i+1] == '"') {
					b.WriteByte('\\')
					b.WriteByte(raw[i+1])
					i += 2
					continue
				}
				b.WriteString(`\\`)
				changed = true
				i++
				continue
			}
			if i+1 < len(raw) {
				next := raw[i+1]
				switch next {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
					b.WriteByte('\\')
					b.WriteByte(next)
					i += 2
					continue
				case 'u':
					if i+6 <= len(raw) && isHexQuad(raw[i+2:i+6]) {
						b.WriteString(raw[i : i+6])
						i += 6
						continue
					}
				}
			}
			// 非法转义或尾部孤立反斜杠：补写一层反斜杠并保留后续字节交由下一轮处理
			b.WriteString(`\\`)
			changed = true
			i++
			continue
		}
		if ch < 0x20 {
			changed = true
			switch ch {
			case '\n':
				b.WriteString(`\n`)
			case '\r':
				b.WriteString(`\r`)
			case '\t':
				b.WriteString(`\t`)
			default:
				fmt.Fprintf(&b, `\u%04x`, ch)
			}
			i++
			continue
		}
		b.WriteByte(ch)
		i++
	}

	if !changed {
		return raw
	}
	return b.String()
}

var (
	salvageNamePattern    = regexp.MustCompile(`"(?:name|tool)"\s*:\s*"([^"\\]+)"`)
	salvageArgsPattern    = regexp.MustCompile(`"(?:arguments|parameters|input|args)"\s*:\s*\{`)
	salvageParamKeyRegex  = regexp.MustCompile(`(?:^|,)\s*"([A-Za-z_][A-Za-z0-9_-]{0,63})"\s*:\s*`)
)

// salvageToolEnvelope 作为兜底解析器：当复杂代码或残缺引号导致状态机仍未通过 json.Unmarshal 时，
// 按顶层参数键边界切片恢复工具名与各字段字符串内容。
func salvageToolEnvelope(payload string) []toolCallEnvelope {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" {
		return nil
	}
	nameMatch := salvageNamePattern.FindStringSubmatch(trimmed)
	if len(nameMatch) < 2 {
		return nil
	}
	toolName := strings.TrimSpace(nameMatch[1])
	argsLoc := salvageArgsPattern.FindStringIndex(trimmed)
	if argsLoc == nil {
		return nil
	}
	argsBody := trimmed[argsLoc[1]:]
	if endBrace := strings.LastIndexByte(argsBody, '}'); endBrace >= 0 {
		argsBody = strings.TrimSpace(argsBody[:endBrace])
		if strings.HasSuffix(argsBody, "}") {
			// 若末尾同时包裹了外层对象的闭合 '}'，剥去末尾这一层 '}'
			argsBody = strings.TrimSpace(strings.TrimSuffix(argsBody, "}"))
		}
	}
	matches := salvageParamKeyRegex.FindAllStringSubmatchIndex(argsBody, -1)
	if len(matches) == 0 {
		return nil
	}

	argMap := make(map[string]any, len(matches))
	for idx, m := range matches {
		key := argsBody[m[2]:m[3]]
		valStart := m[1]
		valEnd := len(argsBody)
		if idx+1 < len(matches) {
			valEnd = matches[idx+1][0]
		}
		valRaw := strings.TrimSpace(argsBody[valStart:valEnd])
		if strings.HasSuffix(valRaw, ",") && idx+1 >= len(matches) {
			valRaw = strings.TrimSpace(strings.TrimSuffix(valRaw, ","))
		}
		if len(valRaw) >= 2 && valRaw[0] == '"' {
			if valRaw[len(valRaw)-1] == '"' {
				valRaw = valRaw[1 : len(valRaw)-1]
			} else {
				valRaw = valRaw[1:]
			}
			isPathKey := strings.Contains(strings.ToLower(key), "path") || strings.Contains(strings.ToLower(key), "dir") || looksLikeRawWindowsPath(valRaw, 0)
			argMap[key] = decodeSalvagedString(valRaw, isPathKey)
			continue
		}
		var parsedVal any
		if json.Unmarshal([]byte(valRaw), &parsedVal) == nil {
			argMap[key] = parsedVal
		} else {
			argMap[key] = valRaw
		}
	}
	if len(argMap) == 0 {
		return nil
	}
	encoded, err := json.Marshal(argMap)
	if err != nil {
		return nil
	}
	return []toolCallEnvelope{{
		Name:      toolName,
		Arguments: json.RawMessage(encoded),
	}}
}

func decodeSalvagedString(s string, rawWinPath bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			n := s[i+1]
			if rawWinPath {
				if n == '\\' || n == '"' {
					b.WriteByte(n)
					i += 2
					continue
				}
				b.WriteByte('\\')
				i++
				continue
			}
			switch n {
			case 'n':
				b.WriteByte('\n')
				i += 2
				continue
			case 'r':
				b.WriteByte('\r')
				i += 2
				continue
			case 't':
				b.WriteByte('\t')
				i += 2
				continue
			case '"', '\\', '/':
				b.WriteByte(n)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func isHexQuad(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// rawArgumentText returns the JSON text a tool call carries. OpenAI arguments
// are normally a JSON string, but models also emit a bare object or an object
// nested as a string; all three shapes are unwrapped here.
func rawArgumentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(string(raw))
}

func normalizeArguments(raw json.RawMessage) string {
	text := rawArgumentText(raw)
	if text == "" || text == "null" {
		return "{}"
	}
	if !json.Valid([]byte(text)) {
		repaired := repairToolCallJSON(text)
		if !json.Valid([]byte(repaired)) {
			return "{}"
		}
		text = repaired
	}
	var compacted any
	if json.Unmarshal([]byte(text), &compacted) != nil {
		return "{}"
	}
	body, err := json.Marshal(compacted)
	if err != nil || len(body) == 0 || string(body) == "null" {
		return "{}"
	}
	return string(body)
}

func repliesFromEnvelopes(envelopes []toolCallEnvelope, allowed map[string]bool) []ToolCallReply {
	out := make([]ToolCallReply, 0, len(envelopes))
	for _, env := range envelopes {
		name, args := env.resolved()
		name = resolveToolName(name, allowed)
		if name == "" {
			continue
		}
		out = append(out, ToolCallReply{
			ID:        "call_" + strings.ReplaceAll(uuid(), "-", ""),
			Name:      name,
			Arguments: normalizeArguments(args),
		})
	}
	return out
}

func findToolTag(text string) (start int, open, close string) {
	start = -1
	for _, tag := range [][2]string{
		{clientToolCallOpen, clientToolCallClose},
		{genericToolCallOpen, genericToolCallClose},
		{functionCallOpen, functionCallClose},
	} {
		if i := strings.Index(text, tag[0]); i >= 0 && (start < 0 || i < start) {
			start, open, close = i, tag[0], tag[1]
		}
	}
	return start, open, close
}

// extractTaggedToolCalls removes valid tool markers and returns the remaining
// text. Invalid or unknown markers are left untouched so ordinary text is
// never lost.
func extractTaggedToolCalls(text string, allowed map[string]bool) (string, []ToolCallReply) {
	var clean strings.Builder
	var replies []ToolCallReply
	rest := text
	changed := false
	for {
		start, open, close := findToolTag(rest)
		if start < 0 || open == "" {
			clean.WriteString(rest)
			break
		}
		bodyStart := start + len(open)
		relEnd := strings.Index(rest[bodyStart:], close)
		if relEnd < 0 {
			clean.WriteString(rest)
			break
		}
		bodyEnd := bodyStart + relEnd
		parsed := repliesFromEnvelopes(parseToolEnvelopes(rest[bodyStart:bodyEnd]), allowed)
		if len(parsed) == 0 {
			clearEnd := bodyEnd + len(close)
			clean.WriteString(rest[:clearEnd])
			rest = rest[clearEnd:]
			continue
		}
		clean.WriteString(rest[:start])
		replies = append(replies, parsed...)
		rest = rest[bodyEnd+len(close):]
		changed = true
	}
	if !changed {
		return text, nil
	}
	return strings.TrimSpace(clean.String()), replies
}

// dropEmptyFences removes a Markdown fence that only wrapped a tool marker.
// Fences around real content are preserved.
func dropEmptyFences(s string) string {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "```") || !strings.HasSuffix(t, "```") || len(t) < 6 {
		return t
	}
	inner := t[3 : len(t)-3]
	if i := strings.IndexByte(inner, '\n'); i >= 0 {
		inner = inner[i+1:]
	}
	if hasVisibleText(inner) {
		return t
	}
	return ""
}

// extractFencedToolCalls accepts a tool call inside a Markdown fence anywhere
// in the message. Fences that do not contain one of the caller's tools are
// left untouched.
func extractFencedToolCalls(text string, allowed map[string]bool) (string, []ToolCallReply) {
	var clean strings.Builder
	var replies []ToolCallReply
	rest := text
	for {
		start := strings.Index(rest, "```")
		if start < 0 {
			clean.WriteString(rest)
			break
		}
		afterOpen := start + 3
		nl := strings.IndexByte(rest[afterOpen:], '\n')
		if nl < 0 {
			clean.WriteString(rest)
			break
		}
		bodyStart := afterOpen + nl + 1
		relEnd := strings.Index(rest[bodyStart:], "```")
		if relEnd < 0 {
			clean.WriteString(rest)
			break
		}
		bodyEnd := bodyStart + relEnd
		parsed := repliesFromEnvelopes(parseToolEnvelopes(strings.TrimSpace(rest[bodyStart:bodyEnd])), allowed)
		if len(parsed) == 0 {
			clean.WriteString(rest[:bodyEnd+3])
			rest = rest[bodyEnd+3:]
			continue
		}
		clean.WriteString(rest[:start])
		replies = append(replies, parsed...)
		rest = rest[bodyEnd+3:]
	}
	if len(replies) == 0 {
		return text, nil
	}
	return dropEmptyFences(strings.TrimSpace(clean.String())), replies
}

// extractBareToolCall accepts a whole-message JSON tool call, optionally
// wrapped in a Markdown fence.
func extractBareToolCall(text string, allowed map[string]bool) (string, []ToolCallReply) {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "```") {
		if i := strings.Index(trimmed, "\n"); i >= 0 {
			trimmed = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(trimmed[i+1:]), "```"))
		}
	}
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return text, nil
	}
	replies := repliesFromEnvelopes(parseToolEnvelopes(trimmed), allowed)
	if len(replies) == 0 {
		return text, nil
	}
	return "", replies
}

func parseClientToolCalls(text string, allowed map[string]bool) (string, []ToolCallReply) {
	clean, replies := extractTaggedToolCalls(text, allowed)
	if len(replies) > 0 {
		return dropEmptyFences(clean), replies
	}
	clean, replies = extractFencedToolCalls(text, allowed)
	if len(replies) > 0 {
		return clean, replies
	}
	return extractBareToolCall(text, allowed)
}

// limitToolReplies enforces tool_choice/parallel_tool_calls limits.
func limitToolReplies(replies []ToolCallReply, mode, name string, parallel bool) []ToolCallReply {
	out := make([]ToolCallReply, 0, len(replies))
	for _, reply := range replies {
		if mode == "function" && name != "" && reply.Name != name {
			continue
		}
		out = append(out, reply)
		if !parallel {
			break
		}
	}
	return out
}

func replyToolCalls(replies []ToolCallReply) []ToolCall {
	out := make([]ToolCall, 0, len(replies))
	for _, r := range replies {
		out = append(out, ToolCall{
			ID:   r.ID,
			Type: "function",
			Function: FunctionCall{
				Name:      r.Name,
				Arguments: r.Arguments,
			},
		})
	}
	return out
}

// nativeToolReplies maps upstream-native tool events to client tool calls.
// Only names the caller declared are exposed.
func nativeToolReplies(calls []ToolCallState, allowed map[string]bool) []ToolCallReply {
	out := make([]ToolCallReply, 0, len(calls))
	for _, call := range calls {
		name := resolveToolName(call.Name, allowed)
		if name == "" {
			continue
		}
		id := strings.TrimSpace(call.ID)
		if id == "" {
			id = "call_" + strings.ReplaceAll(uuid(), "-", "")
		}
		args := strings.TrimSpace(call.Arguments)
		if args == "" || !json.Valid([]byte(args)) {
			args = "{}"
		}
		out = append(out, ToolCallReply{ID: id, Name: name, Arguments: args})
	}
	return out
}

func requestedToolNames(req *ChatRequest) map[string]bool {
	names := make(map[string]bool)
	for _, t := range req.Tools {
		if name := strings.TrimSpace(t.Function.Name); name != "" {
			names[name] = true
		}
	}
	for _, f := range req.Functions {
		if name := strings.TrimSpace(f.Name); name != "" {
			names[name] = true
		}
	}
	return names
}

func parseToolChoice(v any) (mode, name string) {
	switch x := v.(type) {
	case string:
		return strings.ToLower(strings.TrimSpace(x)), ""
	case map[string]any:
		if fn, ok := x["function"].(map[string]any); ok {
			if n, ok := fn["name"].(string); ok {
				return "function", strings.TrimSpace(n)
			}
		}
		if n, ok := x["name"].(string); ok {
			return "function", strings.TrimSpace(n)
		}
		if t, ok := x["type"].(string); ok {
			return strings.ToLower(strings.TrimSpace(t)), ""
		}
	}
	return "auto", ""
}

// ToolCallStart 表示流式工具标签刚出现头部工具名时的早启预告，用于在参数 JSON 生成期间提前开启客户端工具块并闭合 thinking 块。
type ToolCallStart struct {
	ID   string
	Name string
}

// toolBridgeStream 在流式输出期间实时分离普通文本与 <client_tool_call> 工具标记，
// 使普通文本与最终回复逐字即时上屏，且每个工具标记一闭合即立刻下发。
type toolBridgeStream struct {
	allowed          map[string]bool
	choiceMode       string
	choiceName       string
	parallel         bool
	buf              string
	inTag            bool
	tagOpen          string
	tagClose         string
	emittedText      bool
	emittedCalls     int
	holdReleased     bool
	pendingStart     *ToolCallStart
	pendingAnnounced bool
}

func newToolBridgeStream(allowed map[string]bool, choiceMode, choiceName string, parallel bool) *toolBridgeStream {
	return &toolBridgeStream{
		allowed:    allowed,
		choiceMode: choiceMode,
		choiceName: choiceName,
		parallel:   parallel,
	}
}

func (s *toolBridgeStream) Reset() {
	s.buf = ""
	s.inTag = false
	s.tagOpen = ""
	s.tagClose = ""
	s.emittedText = false
	s.emittedCalls = 0
	s.holdReleased = false
	s.pendingStart = nil
	s.pendingAnnounced = false
}

var (
	rePendingToolName     = regexp.MustCompile(`"(?:name|tool)"\s*:\s*"([^"\\]+)"`)
	rePendingToolArgsKey  = regexp.MustCompile(`"(?:arguments|parameters|input|args)"\s*:`)
)

// PeekPendingStart 在模型进入 <client_tool_call> 写入超大 JSON 参数的早期阶段，
// 一旦识别出合法且允许的工具名称，立即预占调用名额并向下游返回 ToolCallStart，避免长时间零帧输出触发客户端假死或 180 秒超时。
func (s *toolBridgeStream) PeekPendingStart() *ToolCallStart {
	if !s.inTag || s.pendingAnnounced || s.pendingStart != nil {
		return nil
	}
	if len(s.buf) < 12 {
		return nil
	}
	head := s.buf
	if closeIdx := strings.Index(head, s.tagClose); closeIdx >= 0 {
		head = head[:closeIdx]
	}
	if len(head) > 512 {
		head = head[:512]
	}
	nameLoc := rePendingToolName.FindStringSubmatchIndex(head)
	if len(nameLoc) < 4 {
		return nil
	}
	if argsLoc := rePendingToolArgsKey.FindStringIndex(head); argsLoc != nil && nameLoc[0] > argsLoc[0] {
		return nil
	}
	rawName := head[nameLoc[2]:nameLoc[3]]
	resolved := resolveToolName(rawName, s.allowed)
	if resolved == "" {
		return nil
	}
	if s.choiceMode == "function" && s.choiceName != "" && resolved != s.choiceName {
		return nil
	}
	if !s.parallel && s.emittedCalls >= 1 {
		return nil
	}
	s.emittedCalls++
	ts := &ToolCallStart{
		ID:   "call_" + strings.ReplaceAll(uuid(), "-", ""),
		Name: resolved,
	}
	s.pendingStart = ts
	s.pendingAnnounced = true
	cp := *ts
	return &cp
}

func (s *toolBridgeStream) acceptCall(r ToolCallReply) bool {
	if s.choiceMode == "function" && s.choiceName != "" && r.Name != s.choiceName {
		return false
	}
	if !s.parallel && s.emittedCalls >= 1 {
		return false
	}
	s.emittedCalls++
	return true
}

// Feed 输入一段上游文本增量，实时输出可上屏的纯文本与已闭合的工具调用列表。
func (s *toolBridgeStream) Feed(delta string) (outText string, outCalls []ToolCallReply) {
	if delta == "" {
		return "", nil
	}
	s.buf += delta
	var textOut strings.Builder

	for s.buf != "" {
		if s.inTag {
			end := strings.Index(s.buf, s.tagClose)
			if end < 0 {
				break
			}
			inner := s.buf[:end]
			s.buf = s.buf[end+len(s.tagClose):]
			s.inTag = false

			parsed := repliesFromEnvelopes(parseToolEnvelopes(inner), s.allowed)
			pending := s.pendingStart
			s.pendingStart = nil
			s.pendingAnnounced = false
			if len(parsed) == 0 {
				if pending != nil {
					outCalls = append(outCalls, ToolCallReply{
						ID:        pending.ID,
						Name:      pending.Name,
						Arguments: "{}",
					})
					continue
				}
				rawTag := s.tagOpen + inner + s.tagClose
				textOut.WriteString(rawTag)
				if hasVisibleText(rawTag) {
					s.emittedText = true
				}
				continue
			}
			for i, tc := range parsed {
				if i == 0 && pending != nil {
					tc.ID = pending.ID
					outCalls = append(outCalls, tc)
					continue
				}
				if s.acceptCall(tc) {
					outCalls = append(outCalls, tc)
				}
			}
			continue
		}

		// 若回复从一开头就可能是代码围栏或裸 JSON 工具调用，暂缓一小段以防伪装格式泄露，
		// 普通文本则零延迟直接放行进入实时流式输出。
		if !s.emittedText && s.emittedCalls == 0 && !s.holdReleased {
			trimmed := strings.TrimLeftFunc(s.buf, unicode.IsSpace)
			if trimmed == "" || trimmed == "`" || trimmed == "``" {
				break
			}
			if strings.HasPrefix(trimmed, "```") {
				nl := strings.IndexByte(trimmed, '\n')
				if nl < 0 {
					if len(trimmed) < 32 {
						break
					}
					s.holdReleased = true
				} else {
					bodyAfterFence := trimmed[nl+1:]
					if closeIdx := strings.Index(bodyAfterFence, "```"); closeIdx >= 0 {
						prefixWS := len(s.buf) - len(trimmed)
						chunkEnd := prefixWS + nl + 1 + closeIdx + 3
						chunk := s.buf[:chunkEnd]
						clean, parsed := parseClientToolCalls(chunk, s.allowed)
						if len(parsed) > 0 {
							s.buf = s.buf[chunkEnd:]
							if clean != "" {
								textOut.WriteString(clean)
								if hasVisibleText(clean) {
									s.emittedText = true
								}
							}
							for _, tc := range parsed {
								if s.acceptCall(tc) {
									outCalls = append(outCalls, tc)
								}
							}
							continue
						}
						s.holdReleased = true
					} else {
						afterBodyTrim := strings.TrimLeftFunc(bodyAfterFence, unicode.IsSpace)
						if afterBodyTrim != "" {
							first := afterBodyTrim[0]
							if first != '<' && first != '{' && first != '[' {
								s.holdReleased = true
							}
						}
						if !s.holdReleased && len(s.buf) > 32*1024 {
							s.holdReleased = true
						}
						if !s.holdReleased {
							break
						}
					}
				}
			} else if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
				if len(s.buf) > 64*1024 {
					s.holdReleased = true
				} else if len(trimmed) < 128 {
					break
				} else {
					head := trimmed
					if len(head) > 256 {
						head = head[:256]
					}
					if !strings.Contains(head, `"name"`) &&
						!strings.Contains(head, `"tool"`) &&
						!strings.Contains(head, `"function"`) &&
						!strings.Contains(head, `"calls"`) {
						s.holdReleased = true
					} else {
						break
					}
				}
			} else {
				s.holdReleased = true
			}
		}

		start, open, close := findToolTag(s.buf)
		if start >= 0 {
			if start > 0 {
				pre := s.buf[:start]
				textOut.WriteString(pre)
				if hasVisibleText(pre) {
					s.emittedText = true
				}
			}
			s.inTag = true
			s.tagOpen = open
			s.tagClose = close
			s.buf = s.buf[start+len(open):]
			continue
		}

		keep := trailingToolTagPrefixLen(s.buf)
		emitLen := len(s.buf) - keep
		if emitLen > 0 {
			safe := s.buf[:emitLen]
			textOut.WriteString(safe)
			if hasVisibleText(safe) {
				s.emittedText = true
			}
			s.buf = s.buf[emitLen:]
		}
		break
	}

	return textOut.String(), outCalls
}

// Flush 在上游流结束后刷出缓冲区中剩余文本或整段兜底解析（如整段围栏/裸 JSON 或流末未闭合标签的工具调用）。
func (s *toolBridgeStream) Flush() (outText string, outCalls []ToolCallReply) {
	if s.inTag {
		pending := s.pendingStart
		s.pendingStart = nil
		s.pendingAnnounced = false
		parsed := repliesFromEnvelopes(parseToolEnvelopes(s.buf), s.allowed)
		if len(parsed) > 0 {
			s.buf = ""
			s.inTag = false
			s.tagOpen = ""
			s.tagClose = ""
			for i, tc := range parsed {
				if i == 0 && pending != nil {
					tc.ID = pending.ID
					outCalls = append(outCalls, tc)
					continue
				}
				if s.acceptCall(tc) {
					outCalls = append(outCalls, tc)
				}
			}
			return "", outCalls
		}
		if pending != nil {
			s.buf = ""
			s.inTag = false
			s.tagOpen = ""
			s.tagClose = ""
			return "", []ToolCallReply{{
				ID:        pending.ID,
				Name:      pending.Name,
				Arguments: "{}",
			}}
		}
		out := s.tagOpen + s.buf
		s.buf = ""
		s.inTag = false
		s.tagOpen = ""
		s.tagClose = ""
		if hasVisibleText(out) {
			s.emittedText = true
		}
		return out, nil
	}
	if s.buf == "" {
		return "", nil
	}
	rem := s.buf
	s.buf = ""
	if !s.emittedText && s.emittedCalls == 0 {
		clean, parsed := parseClientToolCalls(rem, s.allowed)
		if len(parsed) > 0 {
			for _, tc := range parsed {
				if s.acceptCall(tc) {
					outCalls = append(outCalls, tc)
				}
			}
			if hasVisibleText(clean) {
				s.emittedText = true
			}
			return clean, outCalls
		}
	}
	if hasVisibleText(rem) {
		s.emittedText = true
	}
	return rem, nil
}

func trailingToolTagPrefixLen(s string) int {
	maxKeep := 0
	for _, open := range []string{clientToolCallOpen, genericToolCallOpen, functionCallOpen} {
		limit := min(len(open)-1, len(s))
		for k := limit; k > maxKeep; k-- {
			if s[len(s)-k:] == open[:k] {
				maxKeep = k
				break
			}
		}
	}
	return maxKeep
}
