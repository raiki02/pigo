package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Config struct {
	Permissions                              Permissions `json:"-"`
	Workdir, Prompt, Session, Model, BaseURL string
	Mode                                     string
	Thinking                                 string
	ShowThinking                             bool
	APIKey                                   string `json:"-"`
	MCPConfig                                string
	LogFile                                  string      `json:"-"` // explicit -log-file PATH (single shared file)
	LogDir                                   string      `json:"-"` // default per-session log directory
	MCPServers                               []MCPServer `json:"-"`
	AllowMCPStdio                            bool
	Yes                                      bool
	MaxSteps                                 int
	MaxSubagents, SubagentMaxSteps           int
	AutoCompact                              bool
	CompactTrigger, CompactTarget            int
	RequestTimeout, BashTimeout              time.Duration
}

// Parse takes an environment lookup to keep secrets out of tests and diagnostics.
func Parse(args []string, getenv func(string) string) (Config, error) {
	var c Config
	f := flag.NewFlagSet("pigo", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	env := func(k, fallback string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return fallback
	}
	f.StringVar(&c.Workdir, "workdir", ".", "project directory")
	f.StringVar(&c.MCPConfig, "mcp-config", "", "single MCP config file (relative to startup CWD); default workdir/mcp.json")
	f.BoolVar(&c.AllowMCPStdio, "allow-mcp-stdio", false, "allow configured stdio MCP commands to start (skipped otherwise, including plan mode)")
	f.StringVar(&c.LogFile, "log-file", "", "diagnostic log file (default per-session workdir/.pigo/logs/<session-id>.log; 'off' disables)")
	f.StringVar(&c.Prompt, "prompt", "", "single prompt")
	f.StringVar(&c.Session, "session", "", "resume JSONL session")
	f.StringVar(&c.Mode, "mode", "auto", "session mode: auto|plan|execute (not tool authorization)")
	f.StringVar(&c.Model, "model", env("DEEPSEEK_MODEL", "deepseek-flash"), "model")
	f.StringVar(&c.Thinking, "thinking", env("DEEPSEEK_THINKING", "enabled"), "thinking mode: enabled|disabled")
	f.BoolVar(&c.ShowThinking, "show-thinking", true, "show thinking without changing model thinking or persistence")
	f.StringVar(&c.BaseURL, "base-url", env("DEEPSEEK_BASE_URL", "https://api.deepseek.com"), "API base URL")
	var permissionFile string
	f.StringVar(&permissionFile, "permissions", "", "explicit trusted permission rules JSON file")
	f.StringVar(&c.Permissions.Mode, "permission-mode", "default", "default|acceptEdits|dontAsk|bypassPermissions")
	f.BoolVar(&c.Yes, "yes", false, "alias for -permission-mode bypassPermissions")
	f.IntVar(&c.MaxSteps, "max-steps", 40, "requests per turn")
	f.IntVar(&c.MaxSubagents, "max-subagents", 4, "maximum agents per delegation (1..8)")
	f.IntVar(&c.SubagentMaxSteps, "subagent-max-steps", 40, "model requests per child (1..50)")
	f.BoolVar(&c.AutoCompact, "auto-compact", true, "automatically compact context before requests")
	f.IntVar(&c.CompactTrigger, "compact-trigger", 786432, "compaction trigger bytes (messages JSON plus tools JSON)")
	f.IntVar(&c.CompactTarget, "compact-target", 524288, "compaction target bytes (messages JSON plus tools JSON)")
	f.DurationVar(&c.RequestTimeout, "request-timeout", 120*time.Second, "request timeout")
	f.DurationVar(&c.BashTimeout, "bash-timeout", 60*time.Second, "bash timeout")
	if err := f.Parse(args); err != nil {
		return c, err
	}
	if f.NArg() != 0 {
		return c, errors.New("unexpected positional arguments")
	}
	switch c.Mode {
	case "auto", "plan", "execute":
	default:
		return c, errors.New("mode must be auto, plan, or execute")
	}
	switch c.Thinking {
	case "enabled", "disabled":
	default:
		return c, errors.New("thinking must be enabled or disabled")
	}
	if c.MaxSteps <= 0 || c.RequestTimeout <= 0 || c.BashTimeout <= 0 || c.BashTimeout > 300*time.Second {
		return c, errors.New("invalid limits or timeout (bash maximum 300s)")
	}
	if c.MaxSubagents < 1 || c.MaxSubagents > 8 || c.SubagentMaxSteps < 1 || c.SubagentMaxSteps > 50 {
		return c, errors.New("subagent limits require max-subagents 1..8 and subagent-max-steps 1..50")
	}
	if c.CompactTarget <= 0 || c.CompactTarget >= c.CompactTrigger || c.CompactTrigger >= 1048576 {
		return c, errors.New("compaction budgets require 0 < target < trigger < 1048576 bytes")
	}
	if strings.TrimSpace(c.Model) == "" {
		return c, errors.New("model is empty")
	}
	if len(c.Prompt) > 64<<10 {
		return c, errors.New("prompt exceeds 64 KiB")
	}
	if err := ValidateURL(c.BaseURL); err != nil {
		return c, err
	}
	abs, err := filepath.Abs(c.Workdir)
	if err != nil {
		return c, err
	}
	c.Workdir, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return c, fmt.Errorf("workdir: %w", err)
	}
	st, err := os.Stat(c.Workdir)
	if err != nil || !st.IsDir() {
		return c, errors.New("workdir must be a directory")
	}
	switch c.LogFile {
	case "off":
		c.LogFile, c.LogDir = "", ""
	case "":
		c.LogFile, c.LogDir = "", filepath.Join(c.Workdir, ".pigo", "logs")
	default:
		c.LogFile, err = filepath.Abs(c.LogFile)
		if err != nil {
			return c, errors.New("log-file: cannot resolve path")
		}
	}
	var explicit, hasRules, hasMode bool
	f.Visit(func(v *flag.Flag) {
		switch v.Name {
		case "mcp-config":
			explicit = true
		case "permissions":
			hasRules = true
		case "permission-mode":
			hasMode = true
		}
	})
	if c.Yes {
		if hasMode && c.Permissions.Mode != "bypassPermissions" {
			return c, errors.New("-yes conflicts with -permission-mode")
		}
		c.Permissions.Mode = "bypassPermissions"
	}
	switch c.Permissions.Mode {
	case "default", "acceptEdits", "dontAsk", "bypassPermissions":
	default:
		return c, errors.New("permission-mode must be default, acceptEdits, dontAsk or bypassPermissions")
	}
	if hasRules {
		if err := c.Permissions.load(permissionFile); err != nil {
			return c, err
		}
	}
	if explicit {
		if c.MCPConfig == "" {
			return c, errors.New("mcp-config: path is empty")
		}
		c.MCPConfig, err = filepath.Abs(c.MCPConfig)
		if err != nil {
			return c, errors.New("mcp-config: cannot resolve path")
		}
	} else {
		c.MCPConfig = filepath.Join(c.Workdir, "mcp.json")
	}
	c.MCPServers, err = LoadMCP(c.MCPConfig, explicit)
	if err != nil {
		return c, err
	}
	for i := range c.MCPServers {
		c.MCPServers[i].Workdir = c.Workdir
		if c.MCPServers[i].Type == "stdio" && c.MCPServers[i].Cwd != "" {
			resolved, err := ResolveMCPCwd(c.Workdir, c.MCPServers[i].Cwd)
			if err != nil {
				return c, fmt.Errorf("mcp.mcpServers.%s.cwd: %s", c.MCPServers[i].ID, err.Error())
			}
			c.MCPServers[i].Cwd = resolved
		}
	}
	// Protect the actual configuration even when it is not named mcp.json.
	c.Permissions.MCPFile = c.MCPConfig
	if real, err := filepath.EvalSymlinks(c.MCPConfig); err == nil {
		c.Permissions.MCPFile = real
		c.Permissions.MCPInfo, err = os.Stat(real)
		if err != nil {
			return c, errors.New("mcp-config: cannot identify file")
		}
	} else if explicit || !os.IsNotExist(err) {
		return c, errors.New("mcp-config: cannot resolve file")
	}
	c.APIKey = getenv("DEEPSEEK_API_KEY")
	if strings.TrimSpace(c.APIKey) == "" {
		return c, errors.New("DEEPSEEK_API_KEY is required")
	}
	return c, nil
}

// LogPath returns the diagnostic log path for sessionPath. An explicit
// -log-file PATH always wins (one shared file); otherwise each session gets
// <LogDir>/<session-id>.log. Empty result means logging is disabled.
func (c Config) LogPath(sessionPath string) string {
	if c.LogFile != "" {
		return c.LogFile
	}
	if c.LogDir == "" || sessionPath == "" {
		return ""
	}
	id := strings.TrimSuffix(filepath.Base(sessionPath), ".jsonl")
	if id == "" || id == "." || id == ".." {
		return ""
	}
	return filepath.Join(c.LogDir, id+".log")
}

func ValidateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid base URL")
	}
	if u.Scheme == "https" {
		return nil
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme == "http" && (strings.EqualFold(u.Hostname(), "localhost") || ip != nil && ip.IsLoopback()) {
		return nil
	}
	return errors.New("base URL requires HTTPS (HTTP allowed only on loopback)")
}
