package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Permissions is a startup snapshot. Never discover grants in a checkout or log.
type Permissions struct {
	Mode     string
	Rules    []PermissionRule
	File     string
	FileInfo os.FileInfo
	MCPFile  string
	MCPInfo  os.FileInfo
}

type PermissionRule struct {
	Action, Tool, Pattern string
}

var remoteToolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

func parsePermissionRule(action, text string) (PermissionRule, error) {
	bad := errors.New("invalid tool or selector")
	tool, selector, scoped := strings.Cut(text, "(")
	if scoped {
		var ok bool
		selector, ok = strings.CutSuffix(selector, ")")
		if !ok || strings.TrimSpace(selector) == "" || strings.ContainsRune(selector, 0) {
			return PermissionRule{}, bad
		}
	}
	switch tool {
	case "read", "edit", "write":
		// Support segment globs and a final recursive directory suffix only.
		if scoped {
			base := strings.TrimSuffix(selector, "/**")
			if !filepath.IsLocal(base) || path.Clean(base) != base || base == "." || strings.ContainsAny(base, `\[]`) || strings.Contains(base, "**") {
				return PermissionRule{}, bad
			}
		}
	case "bash": // Exact command only. Never treat shell syntax as a safe prefix.
	case "dispatch_subagents":
		if scoped {
			return PermissionRule{}, bad
		}
	case "mcp":
		if scoped {
			server, name, ok := strings.Cut(selector, "/")
			if !ok || !ValidServerID(server) || (name != "*" && !remoteToolName.MatchString(name)) {
				return PermissionRule{}, bad
			}
		}
	default:
		return PermissionRule{}, bad
	}
	return PermissionRule{Action: action, Tool: tool, Pattern: selector}, nil
}

func (p *Permissions) load(file string) error {
	const limit = 64 << 10
	bad := errors.New("permissions: expected a readable regular JSON file up to 64 KiB")
	abs, err := filepath.Abs(file)
	if err != nil || file == "" {
		return bad
	}
	p.File, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return bad
	}
	if st, err := os.Stat(p.File); err != nil || !st.Mode().IsRegular() || st.Size() > limit {
		return bad
	}
	f, err := os.Open(p.File)
	if err != nil {
		return bad
	}
	defer f.Close()
	p.FileInfo, err = f.Stat()
	if err != nil || !p.FileInfo.Mode().IsRegular() {
		return bad
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) > limit || StrictJSON(b) != nil {
		return bad
	}
	obj, err := configObject(b)
	if err != nil {
		return bad
	}
	// Order is independent of the order of keys in the file.
	for _, action := range []string{"deny", "ask", "allow"} {
		raw, ok := obj[action]
		if !ok {
			continue
		}
		delete(obj, action)
		var rules []string
		if json.Unmarshal(raw, &rules) != nil || rules == nil || len(p.Rules)+len(rules) > 256 {
			return errors.New("permissions: expected arrays of at most 256 rules in total")
		}
		for i, text := range rules {
			rule, err := parsePermissionRule(action, text)
			if err != nil {
				return fmt.Errorf("permissions: invalid %s rule at index %d", action, i)
			}
			p.Rules = append(p.Rules, rule)
		}
	}
	if len(obj) != 0 {
		return errors.New("permissions: only deny, ask and allow are supported")
	}
	return nil
}
