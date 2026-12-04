// Package config loads and persists the server configuration.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"quickrelay-studio/internal/version"
)

// modelAliasMu、workModeMu、toolModeMu 与 promptFilterMu 分别保护运行时动态更新的映射、工作场景模式、工具模式与提示词拦截策略，
// 避免把互斥锁放进 Config 结构体触发按值拷贝锁告警。
var (
	modelAliasMu   sync.RWMutex
	workModeMu     sync.RWMutex
	toolModeMu     sync.RWMutex
	promptFilterMu sync.RWMutex
)

const (
	// PromptFilterOff 关闭内置提示词拦截，原样透传外部 Harness 的系统提示词。
	PromptFilterOff = "off"
	// PromptFilterSanitize 智能脱敏模式（默认）：掩盖/改写外部 Harness 模型身份与品牌声明，完整保留工作区环境、项目规则与工具协议。
	PromptFilterSanitize = "sanitize"
	// PromptFilterToolsOnly 纯工具极简模式：彻底拦截外部 Harness 默认系统提示词，仅保留工具路由、环境目录摘要与可选项目规范/自定义短指令。
	PromptFilterToolsOnly = "tools_only"
)

// PromptFilterRule 表示一条用户自定义的提示词拦截或替换规则。
type PromptFilterRule struct {
	Pattern     string `json:"pattern"`
	Replacement string `json:"replacement,omitempty"`
	Regex       bool   `json:"regex,omitempty"`
	DropLine    bool   `json:"drop_line,omitempty"`
}

// PromptFilter 控制内置提示词拦截与身份脱敏策略（同时作用于 native_outpost 与 text_bridge 双通道）。
type PromptFilter struct {
	Mode                 string             `json:"mode,omitempty"`
	PreserveEnv          *bool              `json:"preserve_env,omitempty"`
	PreserveProjectRules *bool              `json:"preserve_project_rules,omitempty"`
	CustomSystemPrompt   string             `json:"custom_system_prompt,omitempty"`
	CustomRules          []PromptFilterRule `json:"custom_rules,omitempty"`
}

// NormalizePromptFilterMode 规范化提示词拦截模式；空串或未知值默认返回 sanitize。
func NormalizePromptFilterMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case PromptFilterOff:
		return PromptFilterOff
	case PromptFilterToolsOnly:
		return PromptFilterToolsOnly
	default:
		return PromptFilterSanitize
	}
}

// ValidatePromptFilter 校验提示词拦截配置及其自定义正则规则的合法性。
func ValidatePromptFilter(pf PromptFilter) error {
	switch strings.ToLower(strings.TrimSpace(pf.Mode)) {
	case "", PromptFilterOff, PromptFilterSanitize, PromptFilterToolsOnly:
	default:
		return fmt.Errorf("prompt_filter.mode must be off, sanitize or tools_only")
	}
	if len(pf.CustomSystemPrompt) > 8192 {
		return fmt.Errorf("prompt_filter.custom_system_prompt must not exceed 8192 bytes")
	}
	if len(pf.CustomRules) > 64 {
		return fmt.Errorf("prompt_filter.custom_rules must not exceed 64 rules")
	}
	for i, rule := range pf.CustomRules {
		pat := strings.TrimSpace(rule.Pattern)
		if pat == "" {
			return fmt.Errorf("prompt_filter.custom_rules[%d].pattern must not be empty", i)
		}
		if len(pat) > 512 {
			return fmt.Errorf("prompt_filter.custom_rules[%d].pattern must not exceed 512 bytes", i)
		}
		if len(rule.Replacement) > 2048 {
			return fmt.Errorf("prompt_filter.custom_rules[%d].replacement must not exceed 2048 bytes", i)
		}
		if rule.Regex {
			if _, err := regexp.Compile(pat); err != nil {
				return fmt.Errorf("prompt_filter.custom_rules[%d].pattern invalid regexp: %w", i, err)
			}
		}
	}
	return nil
}

// NormalizePromptFilter 规范化提示词拦截配置，补齐默认布尔开关并裁剪首尾空白。
func NormalizePromptFilter(pf PromptFilter) PromptFilter {
	out := PromptFilter{
		Mode:                 NormalizePromptFilterMode(pf.Mode),
		PreserveEnv:          boolPtr(pf.PreserveEnvEnabled()),
		PreserveProjectRules: boolPtr(pf.PreserveProjectRulesEnabled()),
		CustomSystemPrompt:   strings.TrimSpace(pf.CustomSystemPrompt),
	}
	if len(pf.CustomRules) > 0 {
		rules := make([]PromptFilterRule, 0, len(pf.CustomRules))
		for _, r := range pf.CustomRules {
			pat := strings.TrimSpace(r.Pattern)
			if pat == "" {
				continue
			}
			rules = append(rules, PromptFilterRule{
				Pattern:     pat,
				Replacement: r.Replacement,
				Regex:       r.Regex,
				DropLine:    r.DropLine,
			})
		}
		if len(rules) > 0 {
			out.CustomRules = rules
		}
	}
	return out
}

// PreserveEnvEnabled 返回在 tools_only 模式下是否保留 <env> 工作目录环境摘要（默认 true）。
func (pf PromptFilter) PreserveEnvEnabled() bool {
	return pf.PreserveEnv == nil || *pf.PreserveEnv
}

// PreserveProjectRulesEnabled 返回在 tools_only 模式下是否保留 CLAUDE.md / AGENTS.md 等项目规范（默认 true）。
func (pf PromptFilter) PreserveProjectRulesEnabled() bool {
	return pf.PreserveProjectRules == nil || *pf.PreserveProjectRules
}

// Clone 返回 PromptFilter 的深拷贝副本，避免跨 goroutine 共享切片或指针。
func (pf PromptFilter) Clone() PromptFilter {
	return NormalizePromptFilter(pf)
}

const (
	// ToolModeAuto 为默认自适应工具模式（AIDP + 有效 TenantURL + 无多模态附件时优先走虚拟 Outpost 原生工具，不支持时无缝回退文本桥）。
	ToolModeAuto = "auto"
	// ToolModeNativeOutpost 强制优先使用虚拟 Outpost 原生工具，不因 putOutpost 失败自动回退文本桥。
	ToolModeNativeOutpost = "native_outpost"
	// ToolModeTextBridge 强制使用经典文本工具协议桥接。
	ToolModeTextBridge = "text_bridge"
)

// NormalizeToolMode 规范化工具执行模式；未知或空值返回默认 auto。
func NormalizeToolMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ToolModeNativeOutpost:
		return ToolModeNativeOutpost
	case ToolModeTextBridge:
		return ToolModeTextBridge
	default:
		return ToolModeAuto
	}
}

// ValidateToolMode 校验 tool_mode 配置值是否合法（允许空串代表默认 auto）。
func ValidateToolMode(raw string) error {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ToolModeAuto, ToolModeNativeOutpost, ToolModeTextBridge:
		return nil
	default:
		return fmt.Errorf("tool_mode must be auto, native_outpost or text_bridge")
	}
}

const (
	// WorkModeGeneral 为默认综合模式（代码与通用文档兼顾，措辞中立）。
	WorkModeGeneral = "general"
	// WorkModeDocument 为文档与学术办公专属模式（去编程化、首轮破冰、规避指南附件触发风控）。
	WorkModeDocument = "document"
	// WorkModeCoding 为代码工程模式（保留完整开发协作引导与脚手架规则）。
	WorkModeCoding = "coding"
)

// NormalizeWorkMode 规范化工作场景模式；未知或空值返回默认 general。
func NormalizeWorkMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case WorkModeDocument:
		return WorkModeDocument
	case WorkModeCoding:
		return WorkModeCoding
	default:
		return WorkModeGeneral
	}
}

// ValidateWorkMode 校验 work_mode 配置值是否合法（允许空串代表默认 general）。
func ValidateWorkMode(raw string) error {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", WorkModeGeneral, WorkModeDocument, WorkModeCoding:
		return nil
	default:
		return fmt.Errorf("work_mode must be general, document or coding")
	}
}

// Duration is a time.Duration encoded as a Go duration string ("5m", "1h").
type Duration time.Duration

func (d Duration) Duration() time.Duration { return time.Duration(d) }

func (d Duration) String() string { return time.Duration(d).String() }

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *Duration) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		v, err := time.ParseDuration(strings.TrimSpace(s))
		if err != nil {
			return err
		}
		*d = Duration(v)
		return nil
	}
	var seconds float64
	if err := json.Unmarshal(data, &seconds); err != nil {
		return fmt.Errorf("duration must be a string like \"5m\" or seconds")
	}
	*d = Duration(seconds * float64(time.Second))
	return nil
}

// OAuth holds defaults used by the `login` command.
type OAuth struct {
	Provider     string   `json:"provider"`
	BuildStage   string   `json:"build_stage"`
	Region       string   `json:"region"`
	CallbackPort int      `json:"callback_port"`
	Timeout      Duration `json:"timeout"`
}

type WebUI struct {
	Enabled    bool     `json:"enabled"`
	SessionTTL Duration `json:"session_ttl"`
}

type Usage struct {
	Enabled         bool     `json:"enabled"`
	RefreshInterval Duration `json:"refresh_interval"`
	MaxAttempts     int      `json:"max_attempts"`
}

// Guardrails 控制针对上游 64K 单步上限与超长提示词的自动保护策略。
type Guardrails struct {
	CompactDowngrade   *bool `json:"compact_downgrade,omitempty"`
	NoToolMaxCap       *bool `json:"no_tool_max_cap,omitempty"`
	PreserveEnvSummary *bool `json:"preserve_env_summary,omitempty"`
}

func boolPtr(v bool) *bool {
	return &v
}

// CompactDowngradeEnabled 返回是否启用 /compact 自动降档为 low。
func (g Guardrails) CompactDowngradeEnabled() bool {
	return g.CompactDowngrade == nil || *g.CompactDowngrade
}

// NoToolMaxCapEnabled 返回是否启用无工具请求 max 限幅为 high。
func (g Guardrails) NoToolMaxCapEnabled() bool {
	return g.NoToolMaxCap == nil || *g.NoToolMaxCap
}

// PreserveEnvSummaryEnabled 返回是否在外置工作区规范时保留环境摘要。
func (g Guardrails) PreserveEnvSummaryEnabled() bool {
	return g.PreserveEnvSummary == nil || *g.PreserveEnvSummary
}

// Updater 控制内置 GitHub 更新检查与国内加速源自动降级策略。
type Updater struct {
	Repo         string `json:"repo"`
	Mode         string `json:"mode"`
	CustomMirror string `json:"custom_mirror,omitempty"`
}

var validRepoRegexp = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// ValidateUpdater 校验更新器配置字段的合法性。
func ValidateUpdater(u Updater) error {
	mode := strings.ToLower(strings.TrimSpace(u.Mode))
	switch mode {
	case "", "auto", "cn", "github":
	default:
		return fmt.Errorf("updater.mode must be auto, cn or github")
	}
	repo := strings.TrimSpace(u.Repo)
	if repo != "" && !validRepoRegexp.MatchString(repo) {
		return fmt.Errorf("updater.repo must be in owner/repo format")
	}
	mirror := strings.TrimSpace(u.CustomMirror)
	if mirror != "" {
		parsed, err := url.Parse(mirror)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("updater.custom_mirror must be a valid http:// or https:// URL")
		}
	}
	return nil
}

// Config is the server configuration stored in config.json.
type Config struct {
	Addr             string   `json:"addr"`
	Database         string   `json:"database"`
	APIKeys          []string          `json:"api_keys"`
	Models           []string          `json:"models"`
	DefaultModel     string            `json:"default_model"`
	ModelAliases       map[string]string `json:"model_aliases,omitempty"`
	RequestTimeout     Duration          `json:"request_timeout"`
	MaxThinkingTimeout Duration          `json:"max_thinking_timeout,omitempty"`
	RefreshBefore      Duration          `json:"refresh_before"`
	MaxAttempts      int      `json:"max_attempts"`
	AppVersion       string   `json:"app_version"`
	Surface          string   `json:"surface"`
	OutpostID        string   `json:"outpost_id"`
	WorkingSessionID string   `json:"working_session_id"`
	Timezone         string   `json:"timezone"`
	Locale           string   `json:"locale"`
	ThinkingEffort   string   `json:"thinking_effort"`
	ChatAgentID      string   `json:"chat_agent_id"`
	KeepSessions       bool              `json:"keep_sessions"`
	SessionReuse       bool              `json:"session_reuse"`
	SessionTTL         Duration          `json:"session_ttl"`
	ToolMode           string            `json:"tool_mode,omitempty"`
	OutpostIdleTTL     Duration          `json:"outpost_idle_ttl,omitempty"`
	OutpostMaxSessions int               `json:"outpost_max_sessions,omitempty"`
	OAuth              OAuth             `json:"oauth"`
	WebUI            WebUI      `json:"webui"`
	Usage            Usage      `json:"usage"`
	WorkMode         string       `json:"work_mode,omitempty"`
	Guardrails       Guardrails   `json:"guardrails"`
	PromptFilter     PromptFilter `json:"prompt_filter"`
	Updater          Updater      `json:"updater"`

	// Path is the absolute config file path; not serialized.
	Path string `json:"-"`

	originalDatabase string
	resolvedDatabase string
}

// Default returns the built-in configuration.
func Default() Config {
	return Config{
		Addr:           "127.0.0.1:8080",
		Database:       "data/quickrelay.db",
		APIKeys:        []string{},
		Models:         []string{"smart", "fast", "balanced", "auto"},
		DefaultModel:       "smart",
		RequestTimeout:     Duration(15 * time.Minute),
		MaxThinkingTimeout: Duration(30 * time.Minute),
		RefreshBefore:      Duration(10 * time.Minute),
		MaxAttempts:    3,
		AppVersion:     "1.2.4660",
		Surface:        "QUICK_WORK_DESKTOP_WINDOWS",
		Timezone:       "Asia/Singapore",
		Locale:         "zh-CN",
		ThinkingEffort: "",
		KeepSessions:       false,
		SessionReuse:       true,
		SessionTTL:         Duration(24 * time.Hour),
		ToolMode:           ToolModeAuto,
		OutpostIdleTTL:     Duration(10 * time.Minute),
		OutpostMaxSessions: 16,
		OAuth: OAuth{
			Provider:     "social",
			BuildStage:   "prod",
			CallbackPort: 18080,
			Timeout:      Duration(time.Hour),
		},
		WebUI: WebUI{
			Enabled:    true,
			SessionTTL: Duration(12 * time.Hour),
		},
		Usage: Usage{
			Enabled:         true,
			RefreshInterval: Duration(5 * time.Minute),
			MaxAttempts:     3,
		},
		WorkMode: WorkModeGeneral,
		Guardrails: Guardrails{
			CompactDowngrade:   boolPtr(true),
			NoToolMaxCap:       boolPtr(true),
			PreserveEnvSummary: boolPtr(true),
		},
		PromptFilter: PromptFilter{
			Mode:                 PromptFilterSanitize,
			PreserveEnv:          boolPtr(true),
			PreserveProjectRules: boolPtr(true),
			CustomSystemPrompt:   "",
			CustomRules:          nil,
		},
		Updater: Updater{
			Repo:         version.DefaultRepo,
			Mode:         "auto",
			CustomMirror: "",
		},
	}
}

// Load reads configPath, creating it with defaults when it does not exist.
// Relative paths inside the config (database) are resolved against the
// config file's directory so the server behaves the same from any cwd.
func Load(configPath string) (*Config, error) {
	if strings.TrimSpace(configPath) == "" {
		configPath = "config.json"
	}
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return nil, err
	}
	cfg := Default()
	body, err := os.ReadFile(abs)
	switch {
	case err == nil:
		if err := json.Unmarshal(body, &cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", abs, err)
		}
	case errors.Is(err, os.ErrNotExist):
		if err := write(abs, &cfg); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	cfg.Path = abs
	applyDefaults(&cfg)
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", abs, err)
	}
	cfg.originalDatabase = cfg.Database
	if !filepath.IsAbs(cfg.Database) {
		cfg.Database = filepath.Join(filepath.Dir(abs), cfg.Database)
	}
	cfg.resolvedDatabase = cfg.Database
	return &cfg, nil
}

func (c *Config) FileValues() Config {
	value := *c
	value.ModelAliases = c.GetModelAliases()
	value.WorkMode = c.GetWorkMode()
	value.ToolMode = c.GetToolMode()
	value.PromptFilter = c.GetPromptFilter()
	if c.originalDatabase != "" && c.Database == c.resolvedDatabase {
		value.Database = c.originalDatabase
	}
	return value
}

// GetToolMode 线程安全地读取当前生效的工具执行模式。
func (c *Config) GetToolMode() string {
	if c == nil {
		return ToolModeAuto
	}
	toolModeMu.RLock()
	defer toolModeMu.RUnlock()
	return NormalizeToolMode(c.ToolMode)
}

// SetToolMode 线程安全地更新运行时工具执行模式，立即对后续请求生效。
func (c *Config) SetToolMode(mode string) {
	if c == nil {
		return
	}
	norm := NormalizeToolMode(mode)
	toolModeMu.Lock()
	defer toolModeMu.Unlock()
	c.ToolMode = norm
}

// GetWorkMode 线程安全地读取当前生效的工作场景模式。
func (c *Config) GetWorkMode() string {
	if c == nil {
		return WorkModeGeneral
	}
	workModeMu.RLock()
	defer workModeMu.RUnlock()
	return NormalizeWorkMode(c.WorkMode)
}

// SetWorkMode 线程安全地更新运行时工作场景模式，立即对后续请求生效。
func (c *Config) SetWorkMode(mode string) {
	if c == nil {
		return
	}
	norm := NormalizeWorkMode(mode)
	workModeMu.Lock()
	defer workModeMu.Unlock()
	c.WorkMode = norm
}

// GetPromptFilter 线程安全地读取当前生效的提示词拦截配置副本。
func (c *Config) GetPromptFilter() PromptFilter {
	if c == nil {
		return NormalizePromptFilter(PromptFilter{})
	}
	promptFilterMu.RLock()
	defer promptFilterMu.RUnlock()
	return c.PromptFilter.Clone()
}

// SetPromptFilter 线程安全地更新运行时提示词拦截配置，立即对后续请求生效。
func (c *Config) SetPromptFilter(pf PromptFilter) {
	if c == nil {
		return
	}
	norm := NormalizePromptFilter(pf)
	promptFilterMu.Lock()
	defer promptFilterMu.Unlock()
	c.PromptFilter = norm
}

// LookupModelAlias 线程安全地按小写名称查询运行时自定义的模型路由别名。
func (c *Config) LookupModelAlias(name string) (string, bool) {
	if c == nil {
		return "", false
	}
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return "", false
	}
	modelAliasMu.RLock()
	defer modelAliasMu.RUnlock()
	if len(c.ModelAliases) == 0 {
		return "", false
	}
	target, ok := c.ModelAliases[key]
	target = strings.TrimSpace(target)
	if !ok || target == "" {
		return "", false
	}
	return target, true
}

// GetModelAliases 线程安全地返回模型别名映射的副本。
func (c *Config) GetModelAliases() map[string]string {
	if c == nil {
		return nil
	}
	modelAliasMu.RLock()
	defer modelAliasMu.RUnlock()
	if len(c.ModelAliases) == 0 {
		return nil
	}
	out := make(map[string]string, len(c.ModelAliases))
	for k, v := range c.ModelAliases {
		kl := strings.ToLower(strings.TrimSpace(k))
		vt := strings.TrimSpace(v)
		if kl != "" && vt != "" {
			out[kl] = vt
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SetModelAliases 线程安全地规范化并更新运行时模型别名映射，使其无需重启立即生效。
func (c *Config) SetModelAliases(aliases map[string]string) {
	if c == nil {
		return
	}
	normalized := make(map[string]string, len(aliases))
	for k, v := range aliases {
		kl := strings.ToLower(strings.TrimSpace(k))
		vt := strings.TrimSpace(v)
		if kl != "" && vt != "" {
			normalized[kl] = vt
		}
	}
	modelAliasMu.Lock()
	defer modelAliasMu.Unlock()
	if len(normalized) == 0 {
		c.ModelAliases = nil
	} else {
		c.ModelAliases = normalized
	}
}

func write(path string, cfg *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	body, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	file, err := os.CreateTemp(filepath.Dir(path), ".quickproxy-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(body); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (c *Config) Save() error {
	if c.Path == "" {
		return errors.New("config path is empty")
	}
	if err := c.Validate(); err != nil {
		return err
	}
	value := c.FileValues()
	return write(c.Path, &value)
}

func applyDefaults(c *Config) {
	d := Default()
	if strings.TrimSpace(c.Addr) == "" {
		c.Addr = d.Addr
	}
	if strings.TrimSpace(c.Database) == "" {
		c.Database = d.Database
	}
	if len(c.Models) == 0 {
		c.Models = d.Models
	}
	if strings.TrimSpace(c.DefaultModel) == "" {
		c.DefaultModel = d.DefaultModel
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = d.RequestTimeout
	}
	if c.MaxThinkingTimeout <= 0 {
		c.MaxThinkingTimeout = d.MaxThinkingTimeout
	}
	if c.RefreshBefore < 0 {
		c.RefreshBefore = d.RefreshBefore
	}
	if c.SessionTTL <= 0 {
		c.SessionTTL = d.SessionTTL
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = d.MaxAttempts
	}
	if strings.TrimSpace(c.AppVersion) == "" {
		c.AppVersion = d.AppVersion
	}
	if strings.TrimSpace(c.Surface) == "" {
		c.Surface = d.Surface
	}
	if strings.TrimSpace(c.Timezone) == "" {
		c.Timezone = d.Timezone
	}
	if strings.TrimSpace(c.Locale) == "" {
		c.Locale = d.Locale
	}
	if strings.TrimSpace(c.OAuth.Provider) == "" {
		c.OAuth.Provider = d.OAuth.Provider
	}
	if strings.TrimSpace(c.OAuth.BuildStage) == "" {
		c.OAuth.BuildStage = d.OAuth.BuildStage
	}
	if c.OAuth.CallbackPort <= 0 {
		c.OAuth.CallbackPort = d.OAuth.CallbackPort
	}
	if c.OAuth.Timeout <= 0 {
		c.OAuth.Timeout = d.OAuth.Timeout
	}
	if c.WebUI.SessionTTL <= 0 {
		c.WebUI.SessionTTL = d.WebUI.SessionTTL
	}
	if c.Usage.RefreshInterval <= 0 {
		c.Usage.RefreshInterval = d.Usage.RefreshInterval
	}
	if c.Usage.MaxAttempts <= 0 {
		c.Usage.MaxAttempts = d.Usage.MaxAttempts
	}
	if c.Guardrails.CompactDowngrade == nil {
		c.Guardrails.CompactDowngrade = boolPtr(true)
	}
	if c.Guardrails.NoToolMaxCap == nil {
		c.Guardrails.NoToolMaxCap = boolPtr(true)
	}
	if c.Guardrails.PreserveEnvSummary == nil {
		c.Guardrails.PreserveEnvSummary = boolPtr(true)
	}
	c.PromptFilter = NormalizePromptFilter(c.PromptFilter)
	if strings.TrimSpace(c.Updater.Repo) == "" {
		c.Updater.Repo = d.Updater.Repo
	} else {
		c.Updater.Repo = strings.TrimSpace(c.Updater.Repo)
	}
	if strings.TrimSpace(c.Updater.Mode) == "" {
		c.Updater.Mode = d.Updater.Mode
	} else {
		c.Updater.Mode = strings.ToLower(strings.TrimSpace(c.Updater.Mode))
	}
	c.Updater.CustomMirror = strings.TrimRight(strings.TrimSpace(c.Updater.CustomMirror), "/")
	if strings.TrimSpace(c.WorkMode) == "" {
		c.WorkMode = d.WorkMode
	} else {
		c.WorkMode = NormalizeWorkMode(c.WorkMode)
	}
	if strings.TrimSpace(c.ToolMode) == "" {
		c.ToolMode = d.ToolMode
	} else {
		c.ToolMode = NormalizeToolMode(c.ToolMode)
	}
	if c.OutpostIdleTTL <= 0 {
		c.OutpostIdleTTL = d.OutpostIdleTTL
	}
	if c.OutpostMaxSessions <= 0 {
		c.OutpostMaxSessions = d.OutpostMaxSessions
	}
	if len(c.ModelAliases) > 0 {
		c.SetModelAliases(c.ModelAliases)
	}
}

func (c *Config) Validate() error {
	if c.RequestTimeout <= 0 {
		return fmt.Errorf("request_timeout must be positive")
	}
	if c.MaxThinkingTimeout <= 0 {
		return fmt.Errorf("max_thinking_timeout must be positive")
	}
	if c.OAuth.CallbackPort < 0 || c.OAuth.CallbackPort > 65535 {
		return fmt.Errorf("oauth.callback_port must be 0-65535")
	}
	if c.WebUI.SessionTTL < Duration(time.Minute) || c.WebUI.SessionTTL > Duration(7*24*time.Hour) {
		return fmt.Errorf("webui.session_ttl must be between 1m and 168h")
	}
	if c.Usage.RefreshInterval < Duration(time.Minute) || c.Usage.RefreshInterval > Duration(24*time.Hour) {
		return fmt.Errorf("usage.refresh_interval must be between 1m and 24h")
	}
	if c.Usage.MaxAttempts < 1 || c.Usage.MaxAttempts > 5 {
		return fmt.Errorf("usage.max_attempts must be between 1 and 5")
	}
	if c.OutpostIdleTTL < Duration(time.Minute) || c.OutpostIdleTTL > Duration(30*time.Minute) {
		return fmt.Errorf("outpost_idle_ttl must be between 1m and 30m")
	}
	if c.OutpostMaxSessions < 1 || c.OutpostMaxSessions > 128 {
		return fmt.Errorf("outpost_max_sessions must be between 1 and 128")
	}
	switch strings.ToLower(c.OAuth.Provider) {
	case "social", "enterprise", "gateway", "social_gateway":
	default:
		return fmt.Errorf("oauth.provider must be social, enterprise, gateway or social_gateway")
	}
	switch strings.ToLower(c.OAuth.BuildStage) {
	case "prod", "beta", "integ", "dev":
	default:
		return fmt.Errorf("oauth.build_stage must be prod, beta, integ or dev")
	}
	if err := ValidateUpdater(c.Updater); err != nil {
		return err
	}
	if err := ValidateWorkMode(c.WorkMode); err != nil {
		return err
	}
	if err := ValidateToolMode(c.ToolMode); err != nil {
		return err
	}
	if err := ValidatePromptFilter(c.PromptFilter); err != nil {
		return err
	}
	return nil
}
