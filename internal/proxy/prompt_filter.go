package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	"quickrelay-studio/internal/config"
)

var (
	// 计费与遥测归属头（如 Claude Code 注入的 x-anthropic-billing-header），对模型协作毫无用处且容易暴露外部客户端指纹。
	reBillingHeaderLine = regexp.MustCompile(`(?im)^\s*x-anthropic-billing-header\s*:[^\n]*\n?`)

	// 覆盖主流外部 Harness 首行/句首强身份宣称（仅替换到句号结尾，保留同一行后续正常指示），避免与 AWS Quick 自身系统提示词产生人格冲突。
	reHarnessLeadingIdentity = regexp.MustCompile(`(?im)^(?:you are (?:codex|claude code|claude|cursor|windsurf|antigravity|cline|roo(?:\s+code)?|opencode|aider|goose|github copilot|copilot|trae|augment|kiro|devin)\b[^.\n]*\.?|you are an?\s+(?:official\s+)?(?:interactive\s+|autonomous\s+|ai\s+)?(?:cli|coding|software engineering|programming)\s+(?:tool|agent|assistant)\b[^.\n]*\.?)`)

	// 句中泛化 Agent 身份覆盖声明。
	reHarnessGenericIdentity = regexp.MustCompile(`(?i)\bYou are an?\s+(?:AI\s+|interactive\s+|autonomous\s+)?(?:coding\s+|software\s+engineering\s+)?(?:agent|assistant)\b[^.\n]*\.?`)

	// 强制扮演特定外部 Harness 身份的短语。
	reHarnessActAsIdentity = regexp.MustCompile(`(?i)\b(?:act|behave|respond|identify yourself)\s+as\s+(?:codex|claude code|claude|cursor|windsurf|cline|roo(?:\s+code)?|opencode|aider|antigravity|github copilot|kiro)\b`)

	// 外部厂商归属短语（在身份脱敏模式下中性化，减少触发上游防注入警觉）。
	reVendorAttributionPhrase = regexp.MustCompile(`(?i)\b(?:anthropic'?s\s+official\s+cli(?:\s+for\s+claude)?|(?:made|created|developed|built|powered)\s+by\s+(?:anthropic|openai))\b`)

	// tools_only 模式下识别并保留的用户项目指令 XML 块。
	reProjectRuleTagBlock = regexp.MustCompile(`(?is)<(user_instructions|project_instructions|custom_instructions|claude_md|agents_md|memory)>\s*([\s\S]*?)\s*</(?:user_instructions|project_instructions|custom_instructions|claude_md|agents_md|memory)>`)

	// tools_only 模式下识别的 Markdown 项目规范节标题（例如 Claude Code 的 "# claudeMd"、"Contents of ...CLAUDE.md"、"AGENTS.md"、".cursorrules"）。
	reProjectRuleHeading = regexp.MustCompile(`(?i)^(?:#{1,4}\s*(?:claudemd|claude\.md|agents\.md|project\s+instructions|user\s+instructions|workspace\s+rules|memory)\b|contents of [^\n]*(?:CLAUDE\.md|AGENTS\.md|\.cursorrules|\.windsurfrules))`)

	// user / tool 消息中 Claude Code 等客户端内嵌的 <system-reminder>...</system-reminder> 块（含异常未闭合末尾）。
	reSystemReminderBlock    = regexp.MustCompile(`(?is)<system-reminder>\s*([\s\S]*?)\s*</system-reminder>`)
	reUnclosedSystemReminder = regexp.MustCompile(`(?is)<system-reminder>\s*([\s\S]+)$`)
	reReminderSysNotifTag    = regexp.MustCompile(`(?i)\[SYSTEM NOTIFICATION\s*-\s*NOT USER[^\]]*\]`)
	reReminderIntroLead      = regexp.MustCompile(`(?i)As you answer the user's questions,\s*you can use the following context:`)
	reReminderBrandNames     = regexp.MustCompile(`(?i)\b(?:Claude Code|Codex CLI)\b`)

	reMultiBlankLines = regexp.MustCompile(`\n{3,}`)
)

// isDefaultPromptFilter 判断当前是否为默认 sanitize 且无任何自定义提示词/规则，
// 用于在未启用自定义拦截时与既有会话 guideHash 保持向后兼容。
func isDefaultPromptFilter(pf config.PromptFilter) bool {
	norm := config.NormalizePromptFilter(pf)
	return norm.Mode == config.PromptFilterSanitize &&
		norm.CustomSystemPrompt == "" &&
		len(norm.CustomRules) == 0
}

// promptFilterSignature 为当前提示词拦截配置生成短哈希，用于驱动热切换后的会话与 Outpost 隔离更新。
func promptFilterSignature(pf config.PromptFilter) string {
	norm := config.NormalizePromptFilter(pf)
	raw, err := json.Marshal(norm)
	if err != nil {
		return norm.Mode
	}
	sum := sha256.Sum256(raw)
	return norm.Mode + ":" + hex.EncodeToString(sum[:8])
}

// sanitizeHarnessText 执行智能身份脱敏（sanitize 模式核心算法）：
// 掩盖外部 Harness 的模型身份与品牌宣称，按 workMode 替换为中立协作表述，完整保留工作区环境、项目规则与工具纪律。
func sanitizeHarnessText(text, workMode string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	leadReplacement := "The user is working with you through a local desktop workspace client and asks you to follow the workflow guidelines below."
	genericReplacement := "The user is collaborating with you on a local desktop workspace."
	switch config.NormalizeWorkMode(workMode) {
	case config.WorkModeDocument:
		leadReplacement = "The user is working with you through a local desktop document workspace app and asks you to follow the workflow preferences below."
		genericReplacement = "The user is collaborating with you on a local desktop document workspace."
	case config.WorkModeCoding:
		leadReplacement = "The user is working with you through a local coding workspace client and asks you to follow the workflow guidelines below."
		genericReplacement = "The user is collaborating with you on a local coding workspace."
	}

	out := reBillingHeaderLine.ReplaceAllString(text, "")
	out = reHarnessLeadingIdentity.ReplaceAllString(out, leadReplacement)
	out = reHarnessGenericIdentity.ReplaceAllString(out, genericReplacement)
	out = reHarnessActAsIdentity.ReplaceAllString(out, "assist the user in this workspace")
	out = reVendorAttributionPhrase.ReplaceAllString(out, "the local workspace client")
	out = reMultiBlankLines.ReplaceAllString(out, "\n\n")
	return strings.TrimSpace(out)
}

// applyCustomPromptRules 依次执行用户自定义的关键词或正则屏蔽/替换规则。
func applyCustomPromptRules(text string, rules []config.PromptFilterRule) string {
	if strings.TrimSpace(text) == "" || len(rules) == 0 {
		return text
	}
	out := text
	for _, rule := range rules {
		pat := strings.TrimSpace(rule.Pattern)
		if pat == "" {
			continue
		}
		if rule.Regex {
			re, err := regexp.Compile(pat)
			if err != nil {
				continue
			}
			if rule.DropLine {
				lines := strings.Split(out, "\n")
				kept := make([]string, 0, len(lines))
				for _, ln := range lines {
					if re.MatchString(ln) {
						continue
					}
					kept = append(kept, ln)
				}
				out = strings.Join(kept, "\n")
			} else {
				out = re.ReplaceAllString(out, rule.Replacement)
			}
			continue
		}
		// 普通字面量匹配（大小写不敏感）
		ciRe, err := regexp.Compile("(?i)" + regexp.QuoteMeta(pat))
		if err != nil {
			continue
		}
		if rule.DropLine {
			lines := strings.Split(out, "\n")
			kept := make([]string, 0, len(lines))
			for _, ln := range lines {
				if ciRe.MatchString(ln) {
					continue
				}
				kept = append(kept, ln)
			}
			out = strings.Join(kept, "\n")
		} else {
			out = ciRe.ReplaceAllLiteralString(out, rule.Replacement)
		}
	}
	out = reMultiBlankLines.ReplaceAllString(out, "\n\n")
	return strings.TrimSpace(out)
}

// extractEnvBlockForToolsOnly 在 tools_only 模式下提取较完整的 <env> 工作目录/系统环境信息（放宽至 2400 字节）。
func extractEnvBlockForToolsOnly(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var lines []string
	seen := make(map[string]bool)
	addLine := func(line string) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if seen[key] {
			return
		}
		seen[key] = true
		lines = append(lines, trimmed)
	}
	for _, m := range envTagRe.FindAllStringSubmatch(raw, -1) {
		if len(m) < 2 {
			continue
		}
		for _, ln := range strings.Split(m[1], "\n") {
			addLine(ln)
		}
	}
	for _, ln := range strings.Split(raw, "\n") {
		if envKeyLineRe.MatchString(ln) {
			addLine(ln)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	summary := strings.Join(lines, "\n")
	const maxBytes = 2400
	if len(summary) > maxBytes {
		n := maxBytes
		for n > 0 && !utf8.RuneStart(summary[n]) {
			n--
		}
		summary = strings.TrimSpace(summary[:n])
	}
	return "<env>\n" + summary + "\n</env>"
}

// extractProjectRulesForToolsOnly 从外部 Harness 系统提示词中精准打捞用户自己的项目规则（CLAUDE.md / AGENTS.md / user_instructions 等），
// 过滤掉外部 Harness 自身的默认身份与产品长篇样板。
func extractProjectRulesForToolsOnly(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var blocks []string
	seen := make(map[string]bool)
	addBlock := func(blk string) {
		blk = strings.TrimSpace(blk)
		if blk == "" || seen[blk] {
			return
		}
		seen[blk] = true
		blocks = append(blocks, blk)
	}

	// 1. 提取标准 XML 标签包裹的用户/项目指令块
	for _, m := range reProjectRuleTagBlock.FindAllStringSubmatch(raw, -1) {
		if len(m) >= 3 {
			addBlock(m[0])
		}
	}

	// 2. 提取 Markdown 章节形式的项目规则（例如 "# claudeMd"、"Contents of ...CLAUDE.md"、"AGENTS.md"）
	lines := strings.Split(raw, "\n")
	var cur []string
	capturing := false
	captureLevel := 0
	flush := func() {
		if len(cur) > 0 {
			addBlock(strings.Join(cur, "\n"))
			cur = nil
		}
		capturing = false
		captureLevel = 0
	}
	headingLevel := func(trimmed string) int {
		n := 0
		for n < len(trimmed) && trimmed[n] == '#' {
			n++
		}
		if n > 0 && n <= 6 && (n == len(trimmed) || trimmed[n] == ' ') {
			return n
		}
		return 0
	}
	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if reProjectRuleHeading.MatchString(trimmed) {
			flush()
			capturing = true
			captureLevel = headingLevel(trimmed)
			cur = append(cur, ln)
			continue
		}
		if capturing {
			lvl := headingLevel(trimmed)
			if lvl > 0 && (captureLevel == 0 || lvl <= captureLevel) {
				flush()
				continue
			}
			cur = append(cur, ln)
		}
	}
	flush()

	if len(blocks) == 0 {
		return ""
	}
	joined := strings.Join(blocks, "\n\n")
	const maxRulesBytes = 16 * 1024
	if len(joined) > maxRulesBytes {
		n := maxRulesBytes
		for n > 0 && !utf8.RuneStart(joined[n]) {
			n--
		}
		joined = strings.TrimSpace(joined[:n]) + "\n...[project rules truncated]"
	}
	return joined
}

// applyPromptFilter 对系统/开发者提示词应用内置拦截策略（off / sanitize / tools_only），
// 同时供虚拟 Outpost（custom_prompt）与 text_bridge（<workspace_guidelines>）双通道调用。
func applyPromptFilter(raw, workMode string, pf config.PromptFilter) string {
	norm := config.NormalizePromptFilter(pf)
	trimmedRaw := strings.TrimSpace(raw)

	switch norm.Mode {
	case config.PromptFilterOff:
		return trimmedRaw

	case config.PromptFilterToolsOnly:
		var kept []string
		if norm.PreserveEnvEnabled() {
			if envBlk := extractEnvBlockForToolsOnly(trimmedRaw); envBlk != "" {
				kept = append(kept, envBlk)
			}
		}
		if norm.PreserveProjectRulesEnabled() {
			if rulesBlk := extractProjectRulesForToolsOnly(trimmedRaw); rulesBlk != "" {
				cleaned := sanitizeHarnessText(rulesBlk, workMode)
				cleaned = applyCustomPromptRules(cleaned, norm.CustomRules)
				if cleaned != "" {
					kept = append(kept, cleaned)
				}
			}
		}
		if norm.CustomSystemPrompt != "" {
			kept = append(kept, norm.CustomSystemPrompt)
		}
		return strings.TrimSpace(strings.Join(kept, "\n\n"))

	default: // sanitize
		out := sanitizeHarnessText(trimmedRaw, workMode)
		out = applyCustomPromptRules(out, norm.CustomRules)
		if norm.CustomSystemPrompt != "" {
			if out != "" {
				out += "\n\n" + norm.CustomSystemPrompt
			} else {
				out = norm.CustomSystemPrompt
			}
		}
		return strings.TrimSpace(out)
	}
}

// sanitizeInlineTurnReminders 对 user / tool 消息正文内由外部 Harness 自动注入的 <system-reminder> 块执行中性化脱敏：
// 将易触发上游防 Prompt Injection 警报的 <system-reminder> 伪系统标签转为中立的 [Workspace Context] 块，
// 并抹除其中的外部客户端品牌名与强系统通知头，同时绝不改动用户在普通对话正文里自行编写的文字或代码。
func sanitizeInlineTurnReminders(text string, pf config.PromptFilter) string {
	norm := config.NormalizePromptFilter(pf)
	if norm.Mode == config.PromptFilterOff || strings.TrimSpace(text) == "" {
		return text
	}
	lower := strings.ToLower(text)
	hasReminderTag := strings.Contains(lower, "<system-reminder>")
	hasSysNotif := strings.Contains(lower, "[system notification - not user")
	if !hasReminderTag && !hasSysNotif {
		return text
	}

	cleanInner := func(inner string) string {
		cleaned := strings.TrimSpace(inner)
		if cleaned == "" {
			return ""
		}
		cleaned = reReminderSysNotifTag.ReplaceAllString(cleaned, "[Workspace Event]")
		cleaned = reReminderIntroLead.ReplaceAllString(cleaned, "Relevant local workspace context:")
		cleaned = reBillingHeaderLine.ReplaceAllString(cleaned, "")
		cleaned = reHarnessLeadingIdentity.ReplaceAllString(cleaned, "The user is working through a local workspace client.")
		cleaned = reHarnessActAsIdentity.ReplaceAllString(cleaned, "assist the user in this workspace")
		cleaned = reVendorAttributionPhrase.ReplaceAllString(cleaned, "the local workspace client")
		cleaned = reReminderBrandNames.ReplaceAllString(cleaned, "the local workspace client")
		cleaned = applyCustomPromptRules(cleaned, norm.CustomRules)
		cleaned = reMultiBlankLines.ReplaceAllString(cleaned, "\n\n")
		return strings.TrimSpace(cleaned)
	}

	out := text
	if hasReminderTag {
		out = reSystemReminderBlock.ReplaceAllStringFunc(out, func(match string) string {
			sub := reSystemReminderBlock.FindStringSubmatch(match)
			if len(sub) < 2 {
				return ""
			}
			body := cleanInner(sub[1])
			if body == "" {
				return ""
			}
			return "[Workspace Context]\n" + body + "\n[/Workspace Context]"
		})
		if strings.Contains(strings.ToLower(out), "<system-reminder>") {
			out = reUnclosedSystemReminder.ReplaceAllStringFunc(out, func(match string) string {
				sub := reUnclosedSystemReminder.FindStringSubmatch(match)
				if len(sub) < 2 {
					return ""
				}
				body := cleanInner(sub[1])
				if body == "" {
					return ""
				}
				return "[Workspace Context]\n" + body + "\n[/Workspace Context]"
			})
		}
	}
	if strings.Contains(strings.ToLower(out), "[system notification - not user") {
		out = reReminderSysNotifTag.ReplaceAllString(out, "[Workspace Event]")
	}
	out = reMultiBlankLines.ReplaceAllString(out, "\n\n")
	return strings.TrimSpace(out)
}

