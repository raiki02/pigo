package tools

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"

	"pigo/internal/config"
	"pigo/internal/deepseek"
)

// PermissionRequest is produced locally, never decoded from model arguments.
type PermissionRequest struct {
	Call        deepseek.ToolCall
	Reason      string
	Target      string // resolved workspace-relative file, if applicable
	CanRemember bool
}

type Confirm func(context.Context, PermissionRequest) bool

// ConfigurePermissions is called during trusted initialization, before dispatch.
func (r *Registry) ConfigurePermissions(p config.Permissions, confirm Confirm) error {
	if r.allow != nil {
		return errors.New("cannot override inherited permissions")
	}
	p.Rules = append([]config.PermissionRule(nil), p.Rules...)
	r.permissions, r.confirm = p, confirm
	return nil
}

type permissionTarget struct {
	tool, value, resolved string
	sensitive             bool
}

func matchFile(pattern, name string, restrictive bool) bool {
	// Match restrictions conservatively on case-insensitive filesystems too.
	if restrictive {
		pattern, name = strings.ToLower(pattern), strings.ToLower(name)
	}
	if dir, ok := strings.CutSuffix(pattern, "/**"); ok {
		pattern = dir
		for name != "." {
			if match, _ := path.Match(pattern, name); match {
				return true
			}
			name = path.Dir(name)
		}
		return false
	}
	match, _ := path.Match(pattern, name)
	return match
}

func (t permissionTarget) matches(rule config.PermissionRule) bool {
	if rule.Tool != t.tool {
		return false
	}
	if rule.Pattern == "" {
		return true
	}
	switch t.tool {
	case "mcp":
		server, _, _ := strings.Cut(t.value, "/")
		return rule.Pattern == t.value || rule.Pattern == server+"/*"
	case "bash":
		return rule.Pattern == t.value
	default:
		strict := rule.Action != "allow"
		a := matchFile(rule.Pattern, t.value, strict)
		b := matchFile(rule.Pattern, t.resolved, strict)
		if strict {
			return a || b
		}
		return a && b
	}
}

func sensitiveFile(name string) bool {
	for _, part := range strings.Split(strings.ToLower(name), "/") {
		switch part {
		case ".git", ".claude", ".env", "mcp.json":
			return true
		}
		if strings.HasPrefix(part, ".env.") {
			return true
		}
	}
	return strings.HasPrefix(strings.ToLower(name), ".pigo/sessions/")
}

// A rule can only narrow workflow/role restrictions, never open those gates.
func (r *Registry) decision(t permissionTarget) (action, reason string) {
	var ask, allow bool
	for _, rule := range r.permissions.Rules {
		if !t.matches(rule) {
			continue
		}
		switch rule.Action {
		case "deny":
			return "deny", "blocked by permission rule"
		case "ask":
			ask = true
		case "allow":
			allow = true
		}
	}
	switch {
	case ask:
		return "ask", "explicit ask rule"
	case t.sensitive || (t.resolved != "" && (sensitiveFile(t.value) || sensitiveFile(t.resolved))):
		return "ask", "sensitive file"
	case allow, t.tool == "read", t.tool == "ls", t.tool == "glob", t.tool == "grep", t.tool == "dispatch_subagents", r.permissions.Mode == "bypassPermissions":
		return "allow", ""
	case r.permissions.Mode == "acceptEdits" && (t.tool == "write" || t.tool == "edit"):
		return "allow", ""
	default:
		return "ask", "ordinary confirmation"
	}
}

var errProtectedPolicy = errors.New("permission rules file is protected")

func denied(reason string) string {
	return Failure("denied", reason, "Stop and ask the user. Do not repeat or bypass this denial.")
}

// Staged edits are not executed or pre-approved. Check explicit denials now;
// evaluate the full policy again when the approved plan is actually applied.
func (r *Registry) checkPermission(ctx context.Context, c deepseek.ToolCall, t permissionTarget, staging bool) string {
	action, reason := r.decision(t)
	if action == "deny" {
		return denied(reason)
	}
	if staging || action == "allow" {
		return ""
	}
	if r.permissions.Mode == "dontAsk" {
		return denied("confirmation disabled by dontAsk: " + reason)
	}
	if ctx.Err() != nil {
		return denied("confirmation canceled")
	}
	var ok bool
	if r.confirm != nil {
		ok = r.confirm(ctx, PermissionRequest{Call: c, Reason: reason, Target: t.resolved,
			CanRemember: r.allow == nil && reason == "ordinary confirmation" && t.resolved != "" && t.value == t.resolved})
	} else if r.Authorize != nil {
		ok = r.Authorize(ctx, c)
	}
	if !ok {
		return denied("permission denied: " + reason)
	}
	return ""
}

func (r *Registry) localTarget(name string, a args) (permissionTarget, error) {
	t := permissionTarget{tool: name}
	if name == "bash" {
		t.value = *a.Command
		return t, nil
	}
	writing := name == "write" || name == "edit"
	requested := ""
	if a.Path != nil {
		requested = *a.Path
	} else if name == "ls" || name == "glob" || name == "grep" {
		requested = "."
	}
	if requested == "" {
		return t, errors.New("missing path")
	}
	// Resolve even a missing final component for a write, using its real parent.
	real, err := r.path(requested, writing)
	if err != nil {
		return t, err
	}
	if !filepath.IsAbs(requested) {
		requested = filepath.Join(r.Workdir, requested)
	}
	t.value, err = filepath.Rel(r.Workdir, requested)
	if err != nil {
		return t, err
	}
	t.resolved, err = filepath.Rel(r.Workdir, real)
	if err != nil {
		return t, err
	}
	p := r.permissions
	if real == p.File {
		return t, errProtectedPolicy
	}
	t.sensitive = real == p.MCPFile
	if p.FileInfo != nil || p.MCPInfo != nil || len(r.protected) > 0 {
		st, err := os.Stat(real)
		if err != nil && !os.IsNotExist(err) {
			return t, err
		}
		same := func(info os.FileInfo) bool { return st != nil && info != nil && os.SameFile(st, info) }
		if same(p.FileInfo) {
			return t, errProtectedPolicy
		}
		t.sensitive = t.sensitive || same(p.MCPInfo)
		for _, pf := range r.protected {
			if real == pf.path || same(pf.info) {
				t.sensitive = true
			}
		}
	}
	return t, nil
}

// Re-resolve immediately after interactive confirmation, before touching data.
func (r *Registry) checkedPath(a args, target permissionTarget) (string, error) {
	current, err := r.localTarget(target.tool, a)
	if err != nil {
		return "", err
	}
	if current != target {
		return "", os.ErrPermission
	}
	return filepath.Join(r.Workdir, current.resolved), nil
}
