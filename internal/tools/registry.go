package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"pigo/internal/config"
	"pigo/internal/deepseek"
	"pigo/internal/mcp"
)

const MaxFile = 1 << 20
const MaxOutput = 64 << 10

var ErrBusinessLocked = errors.New("business execution is locked")

func builtinCapability(name string) mcp.ToolCapability {
	switch name {
	case "read", "ls", "glob", "grep":
		return mcp.CapabilityRead
	case "write", "edit":
		return mcp.CapabilityEdit
	case "bash":
		return mcp.CapabilityExecute
	}
	return mcp.CapabilityUnknown
}

type Authorize func(context.Context, deepseek.ToolCall) bool

// Dispatcher is an in-process control handler. Validate must remain purely local.
// Dispatch waits for all children; neither method grants business authorization.
type Dispatcher interface {
	Validate(string) error
	Dispatch(context.Context, string) string
}

// RemoteClient exposes a completed service discovery snapshot.
// Initialized and Definitions expose a completed discovery snapshot; Validate
// must be purely local. *mcp.Client implements this interface.
type RemoteClient interface {
	Initialized() bool
	Definitions() []deepseek.ToolDefinition
	Validate(name, arguments string) error
	Call(context.Context, string, string) (mcp.Result, error)
	ToolIdentity(name string) (serverID, origin, remoteName string, ok bool)
}

type capabilityProvider interface {
	Capability(name string) (mcp.ToolCapabilitySnapshot, bool)
}

var _ RemoteClient = (*mcp.Client)(nil)

// RemoteToolInfo is trusted local identity metadata, not remote service metadata.
// Result text is untrusted model data; CLI consumers must not print it raw.
type RemoteToolInfo struct {
	Source     string
	Origin     string
	RemoteName string
}

type remoteRoute struct {
	info       RemoteToolInfo
	client     RemoteClient
	capability mcp.ToolCapabilitySnapshot
}

type PendingOperation struct {
	ToolName    string
	Arguments   string
	Capability  mcp.ToolCapability
	Fingerprint string
}

type protectedFile struct {
	path string
	info os.FileInfo
}

type Registry struct {
	Workdir         string
	BashTimeout     time.Duration
	Authorize       Authorize
	permissions     config.Permissions
	confirm         Confirm
	protected       []protectedFile
	businessAllowed bool
	planningAllowed bool
	remoteDefs      []deepseek.ToolDefinition
	remoteTools     map[string]remoteRoute
	remoteVersion   uint64
	pending         []PendingOperation
	allow           map[string]bool // nil for a full Registry; non-nil for an immutable subset
	dispatch        Dispatcher
}
type args struct {
	Path    *string `json:"path,omitempty"`
	Offset  *int    `json:"offset,omitempty"`
	Limit   *int    `json:"limit,omitempty"`
	Content *string `json:"content,omitempty"`
	Old     *string `json:"old_text,omitempty"`
	New     *string `json:"new_text,omitempty"`
	Command *string `json:"command,omitempty"`
	Timeout *int    `json:"timeout_seconds,omitempty"`
	Pattern *string `json:"pattern,omitempty"`
	Glob    *string `json:"glob,omitempty"`
	Context *int    `json:"context,omitempty"`
}

func New(workdir string, timeout time.Duration, auth Authorize) (*Registry, error) {
	p, err := filepath.Abs(workdir)
	if err != nil {
		return nil, err
	}
	p, err = filepath.EvalSymlinks(p)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(p)
	if err != nil || !st.IsDir() {
		return nil, errors.New("workdir must be directory")
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if timeout > 300*time.Second {
		return nil, errors.New("bash timeout exceeds 300s")
	}
	return &Registry{Workdir: p, BashTimeout: timeout, Authorize: auth}, nil
}

// SubRegistry derives an independently gated view of the current tool snapshot.
// The caller serializes derivation with parent registration. Clients are borrowed;
// a child must not close them. Definitions, routes and capability slices are copied.
func (r *Registry) SubRegistry(allow []string) (*Registry, error) {
	if len(allow) == 0 {
		return nil, errors.New("subagent tool allowlist is empty")
	}
	known := map[string]deepseek.ToolDefinition{}
	for _, def := range r.Definitions() {
		known[def.Function.Name] = def
	}
	out := &Registry{
		Workdir: r.Workdir, BashTimeout: r.BashTimeout, Authorize: r.Authorize,
		protected:   append([]protectedFile(nil), r.protected...),
		permissions: r.permissions, confirm: r.confirm,
		remoteVersion: r.remoteVersion, allow: map[string]bool{}, remoteTools: map[string]remoteRoute{},
	}
	for _, name := range allow {
		def, exists := known[name]
		if !exists || out.allow[name] || name == "dispatch_subagents" || name == "propose_plan" {
			return nil, errors.New("invalid subagent tool allowlist")
		}
		out.allow[name] = true
		if route, remote := r.remoteTools[name]; remote {
			route.capability.Reasons = append([]string(nil), route.capability.Reasons...)
			out.remoteTools[name] = route
			def.Function.Parameters = append(json.RawMessage(nil), def.Function.Parameters...)
			out.remoteDefs = append(out.remoteDefs, def)
		}
	}
	sort.Slice(out.remoteDefs, func(i, j int) bool {
		return out.remoteDefs[i].Function.Name < out.remoteDefs[j].Function.Name
	})
	return out, nil
}

// SetDispatch is trusted initialization, serialized with parent turns.
func (r *Registry) SetDispatch(dispatch Dispatcher) error {
	if r.allow != nil {
		return errors.New("subagent cannot configure delegation")
	}
	r.dispatch = dispatch
	return nil
}

func (r *Registry) DelegationEnabled() bool { return r.allow == nil && r.dispatch != nil }

func (r *Registry) checkToolAllowed(name string) error {
	if r.allow != nil && !r.allow[name] {
		return errors.New("tool is outside subagent allowlist")
	}
	return nil
}

// SetBusinessAllowed controls the workflow gate independently of Authorize.
// New registries are locked. The Agent must only open the gate after the
// permitting workflow is persisted, and close it on termination or failure.
// Like tool execution, permission changes must be serialized by the caller.
func (r *Registry) SetBusinessAllowed(allowed bool) {
	r.businessAllowed = allowed
	r.planningAllowed = false
}

func (r *Registry) SetPlanningAllowed(allowed bool) {
	r.planningAllowed = allowed
	r.businessAllowed = false
}

func (r *Registry) DiscardPendingOperations() { r.pending = nil }

func (r *Registry) PendingOperations() []PendingOperation {
	return append([]PendingOperation(nil), r.pending...)
}

func (r *Registry) ApplyPendingOperations(ctx context.Context) error {
	pending := r.PendingOperations()
	for _, operation := range pending {
		if route, ok := r.remoteTools[operation.ToolName]; ok {
			if route.capability.Fingerprint != operation.Fingerprint || route.capability.Capability != mcp.CapabilityEdit {
				return errors.New("MCP: pending operation is stale")
			}
		} else if operation.Fingerprint != "builtin-"+operation.ToolName {
			return errors.New("pending operation is stale")
		}
		call := deepseek.ToolCall{ID: "pending", Type: "function", Function: deepseek.FunctionCall{Name: operation.ToolName, Arguments: operation.Arguments}}
		if err := r.Validate(call); err != nil {
			return err
		}
		if result := r.Execute(ctx, call); Inspect(result).Failed() {
			return errors.New("pending operation failed")
		}
	}
	r.pending = nil
	return nil
}

func (r *Registry) capture(name, arguments string, capability mcp.ToolCapability, fingerprint string) string {
	r.pending = append(r.pending, PendingOperation{ToolName: name, Arguments: arguments, Capability: capability, Fingerprint: fingerprint})
	b, _ := json.Marshal(map[string]any{"status": "captured", "executed": false, "message": "Operation recorded for later approval and was not applied."})
	return string(b)
}

// SetRemote atomically registers all service snapshots without network I/O.
// A failure removes the previous registration and never exposes partial tools.
// Like execution and gate changes, callers must serialize registration.
func (r *Registry) SetRemote(clients ...RemoteClient) error {
	if r.allow != nil {
		return errors.New("subagent tool snapshot cannot be replaced")
	}
	r.remoteDefs, r.remoteTools = nil, nil
	r.remoteVersion++
	identities := map[string]remoteRoute{}
	var snapshot []deepseek.ToolDefinition
	for _, client := range clients {
		if client == nil {
			continue
		}
		v := reflect.ValueOf(client)
		if v.Kind() == reflect.Ptr && v.IsNil() {
			continue
		}
		if !client.Initialized() {
			return errors.New("MCP: client is not ready")
		}
		defs := client.Definitions()
		if len(defs) > 64 {
			return errors.New("MCP: service exceeds 64 tools")
		}
		for _, def := range defs {
			name := def.Function.Name
			id, origin, remote, known := client.ToolIdentity(name)
			if _, duplicate := identities[name]; !known || duplicate || !config.ValidServerID(id) ||
				name != mcp.ModelName(id, remote) || def.Type != "function" || mcp.ValidateSchema(def.Function.Parameters) != nil {
				return errors.New("MCP: invalid or conflicting tool snapshot")
			}
			var capability mcp.ToolCapabilitySnapshot
			if provider, supported := client.(capabilityProvider); supported {
				var capabilityOK bool
				capability, capabilityOK = provider.Capability(name)
				if !capabilityOK || capability.ServerID != id || capability.RemoteName != remote || capability.Fingerprint == "" {
					return errors.New("MCP: invalid capability snapshot")
				}
			} else {
				capability = mcp.ToolCapabilitySnapshot{ServerID: id, RemoteName: remote, Capability: mcp.CapabilityUnknown, ClassifierVersion: "unavailable"}
			}
			identities[name] = remoteRoute{info: RemoteToolInfo{Source: id, Origin: origin, RemoteName: remote}, client: client, capability: capability}
			def.Function.Parameters = append(json.RawMessage(nil), def.Function.Parameters...)
			snapshot = append(snapshot, def)
		}
		serviceBytes, err := json.Marshal(defs)
		if err != nil || len(serviceBytes) > 64<<10 || !client.Initialized() {
			return errors.New("MCP: invalid or unavailable service snapshot")
		}
	}
	// Reserve builtins plus both parent workflow control tools.
	if len(snapshot)+len(Definitions())+2 > 128 {
		return errors.New("MCP: total tools exceed 128")
	}
	all := append(Definitions(), snapshot...)
	all = append(all, DelegateDefinition())
	encoded, err := json.Marshal(all)
	// Reserve enough for the fixed propose_plan definition as well.
	if err != nil || len(encoded)+1024 > 256<<10 {
		return errors.New("MCP: total definitions exceed 256 KiB")
	}
	sort.Slice(snapshot, func(i, j int) bool {
		return snapshot[i].Function.Name < snapshot[j].Function.Name
	})
	r.remoteDefs, r.remoteTools = snapshot, identities
	return nil
}

// RemoteTool recognizes only exact names in this Registry's registered snapshot.
// No prefix, tool description or readOnlyHint can establish remote identity.
func (r *Registry) RemoteTool(name string) (RemoteToolInfo, bool) {
	info, ok := r.remoteTools[name]
	return info.info, ok
}

// Definitions returns builtins followed by the frozen remote snapshots, with
// independent parameter storage on every call. Global Definitions stays builtin-only.
func (r *Registry) PlanningDefinitions() []deepseek.ToolDefinition {
	return r.Definitions()
}

func (r *Registry) Capability(name string) (mcp.ToolCapability, bool) {
	if r.checkToolAllowed(name) != nil {
		return mcp.CapabilityUnknown, false
	}
	if capability := builtinCapability(name); capability != mcp.CapabilityUnknown {
		return capability, true
	}
	route, ok := r.remoteTools[name]
	if !ok {
		return mcp.CapabilityUnknown, false
	}
	return route.capability.Capability, true
}

func (r *Registry) Definitions() []deepseek.ToolDefinition {
	var defs []deepseek.ToolDefinition
	for _, def := range Definitions() {
		if r.checkToolAllowed(def.Function.Name) == nil {
			defs = append(defs, def)
		}
	}
	for _, def := range r.remoteDefs {
		def.Function.Parameters = append(json.RawMessage(nil), def.Function.Parameters...)
		defs = append(defs, def)
	}
	return defs
}

func (r *Registry) checkBusinessAllowed(name string) error {
	if err := r.checkToolAllowed(name); err != nil {
		return err
	}
	if r.planningAllowed {
		if _, known := r.Capability(name); known {
			return nil
		}
		return ErrBusinessLocked
	}
	if _, remote := r.remoteTools[name]; remote && !r.businessAllowed {
		return ErrBusinessLocked
	}
	if builtinCapability(name) != mcp.CapabilityRead && !r.businessAllowed {
		return ErrBusinessLocked
	}
	return nil
}

func (r *Registry) protect(path, kind string) error {
	p, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	p, err = filepath.EvalSymlinks(p)
	if err != nil {
		return err
	}
	info, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New(kind + " is not a regular file")
	}
	r.protected = append(r.protected, protectedFile{p, info})
	return nil
}

// ProtectSession protects the opened session from write/edit, including hardlinks.
func (r *Registry) ProtectSession(path string) error { return r.protect(path, "session") }

// ProtectFile protects an additional trusted local file, such as the
// diagnostic log, from write/edit, including hardlinks.
func (r *Registry) ProtectFile(path string) error { return r.protect(path, "log") }
func Definitions() []deepseek.ToolDefinition {
	specs := []struct{ name, desc, properties, required string }{
		{"read", "Read a workspace text file; offset starts at 1", `"path":{"type":"string"},"offset":{"type":"integer","minimum":1},"limit":{"type":"integer","minimum":1}`, `"path"`},
		{"ls", "List a workspace directory (read-only); directories first, sorted by name; skips .git/.pigo and sensitive entries", `"path":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":500}`, ``},
		{"glob", "Find files matching a workspace-relative glob pattern (read-only); supports *, ?, [...] and **; skips .git/.pigo and sensitive files", `"pattern":{"type":"string"},"path":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":500}`, `"pattern"`},
		{"grep", "Search workspace files with a Go regexp (read-only); optional glob filter, 0-3 context lines and max matches", `"pattern":{"type":"string"},"path":{"type":"string"},"glob":{"type":"string"},"context":{"type":"integer","minimum":0,"maximum":3},"limit":{"type":"integer","minimum":1,"maximum":200}`, `"pattern"`},
		{"write", "Create or overwrite a workspace file (requires permission)", `"path":{"type":"string"},"content":{"type":"string"}`, `"path","content"`},
		{"edit", "Replace exactly one occurrence (requires permission)", `"path":{"type":"string"},"old_text":{"type":"string"},"new_text":{"type":"string"}`, `"path","old_text","new_text"`},
		{"bash", "Run bash -lc (not a sandbox; requires permission)", `"command":{"type":"string"},"timeout_seconds":{"type":"integer","minimum":1,"maximum":300}`, `"command"`},
	}
	var defs []deepseek.ToolDefinition
	for _, s := range specs {
		defs = append(defs, deepseek.ToolDefinition{Type: "function", Function: deepseek.FunctionDefinition{Name: s.name, Description: s.desc, Parameters: json.RawMessage(`{"type":"object","properties":{` + s.properties + `},"required":[` + s.required + `],"additionalProperties":false}`)}})
	}
	return defs
}
func parse(name, raw string) (args, error) {
	var a args
	allowed := map[string]bool{}
	required := []string{}
	switch name {
	case "read":
		required = []string{"path"}
		allowed = map[string]bool{"path": true, "offset": true, "limit": true}
	case "ls":
		allowed = map[string]bool{"path": true, "limit": true}
	case "glob":
		required = []string{"pattern"}
		allowed = map[string]bool{"pattern": true, "path": true, "limit": true}
	case "grep":
		required = []string{"pattern"}
		allowed = map[string]bool{"pattern": true, "path": true, "glob": true, "context": true, "limit": true}
	case "write":
		required = []string{"path", "content"}
		allowed = map[string]bool{"path": true, "content": true}
	case "edit":
		required = []string{"path", "old_text", "new_text"}
		allowed = map[string]bool{"path": true, "old_text": true, "new_text": true}
	case "bash":
		required = []string{"command"}
		allowed = map[string]bool{"command": true, "timeout_seconds": true}
	default:
		return a, errors.New("unknown tool")
	}
	var fields map[string]json.RawMessage
	if config.StrictJSON([]byte(raw)) != nil || json.Unmarshal([]byte(raw), &fields) != nil || fields == nil {
		return a, errors.New("arguments must be object")
	}
	for k, v := range fields {
		if !allowed[k] || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return a, fmt.Errorf("invalid field %s", k)
		}
	}
	for _, k := range required {
		if _, ok := fields[k]; !ok {
			return a, fmt.Errorf("missing field %s", k)
		}
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&a); err != nil {
		return a, err
	}
	if a.Path != nil && strings.TrimSpace(*a.Path) == "" {
		return a, errors.New("empty path")
	}
	if a.Offset != nil && *a.Offset < 1 || a.Limit != nil && *a.Limit < 1 {
		return a, errors.New("offset and limit must be positive")
	}
	if a.Content != nil && len(*a.Content) > MaxFile {
		return a, errors.New("content exceeds 1 MiB")
	}
	if a.Old != nil && *a.Old == "" {
		return a, errors.New("old_text is empty")
	}
	if a.Command != nil && strings.TrimSpace(*a.Command) == "" {
		return a, errors.New("command is empty")
	}
	if a.Timeout != nil && (*a.Timeout < 1 || *a.Timeout > 300) {
		return a, errors.New("timeout must be 1..300 seconds")
	}
	switch name {
	case "ls", "glob":
		if a.Limit != nil && *a.Limit > maxSearchLimit {
			return a, fmt.Errorf("limit must be 1..%d", maxSearchLimit)
		}
	case "grep":
		if a.Limit != nil && *a.Limit > maxGrepLimit {
			return a, fmt.Errorf("limit must be 1..%d", maxGrepLimit)
		}
		if a.Context != nil && (*a.Context < 0 || *a.Context > maxGrepContext) {
			return a, fmt.Errorf("context must be 0..%d", maxGrepContext)
		}
	}
	if name == "glob" || name == "grep" {
		if err := validateSearchArgs(name, a); err != nil {
			return a, err
		}
	}
	return a, nil
}
func (r *Registry) Validate(c deepseek.ToolCall) error {
	if err := r.checkToolAllowed(c.Function.Name); err != nil {
		return err
	}
	if c.Function.Name == "dispatch_subagents" {
		if !r.DelegationEnabled() {
			return errors.New("subagent dispatch is unavailable")
		}
		if err := r.checkBusinessAllowed(c.Function.Name); err != nil {
			return err
		}
		if _, err := ParseDelegateArguments(c.Function.Arguments); err != nil {
			return err
		}
		return r.dispatch.Validate(c.Function.Arguments)
	}
	if route, remote := r.remoteTools[c.Function.Name]; remote {
		if err := route.client.Validate(c.Function.Name, c.Function.Arguments); err != nil {
			return errors.New("MCP: invalid or unavailable tool arguments")
		}
		return r.checkBusinessAllowed(c.Function.Name)
	}
	if _, err := parse(c.Function.Name, c.Function.Arguments); err != nil {
		return err
	}
	return r.checkBusinessAllowed(c.Function.Name)
}
func ErrorResult(err error) string {
	b, _ := json.Marshal(map[string]string{"error": err.Error()})
	return string(b)
}

func planningDenied(capability mcp.ToolCapability) string {
	b, _ := json.Marshal(map[string]any{
		"status": "denied", "capability": capability, "executed": false,
		"message": "This capability is not allowed during planning.",
	})
	return string(b)
}

func (r *Registry) Execute(ctx context.Context, c deepseek.ToolCall) string {
	name := c.Function.Name
	if err := r.checkBusinessAllowed(name); err != nil {
		return ErrorResult(err)
	}
	if err := ctx.Err(); err != nil {
		return ErrorResult(err)
	}
	if name == "dispatch_subagents" {
		if err := r.Validate(c); err != nil {
			return ErrorResult(err)
		}
		if rejection := r.checkPermission(ctx, c, permissionTarget{tool: name}, false); rejection != "" {
			return rejection
		}
		if err := ctx.Err(); err != nil {
			return ErrorResult(err)
		}
		if !r.businessAllowed {
			return ErrorResult(ErrBusinessLocked)
		}
		return r.dispatch.Dispatch(ctx, c.Function.Arguments)
	}
	if _, remote := r.remoteTools[name]; remote {
		return r.executeRemote(ctx, c)
	}
	a, err := parse(name, c.Function.Arguments)
	if err != nil {
		return ErrorResult(err)
	}
	if r.planningAllowed && name == "bash" {
		return planningDenied(mcp.CapabilityExecute)
	}
	staging := r.planningAllowed && builtinCapability(name) == mcp.CapabilityEdit
	// Reads retry the whole operation under one budget. Never prompt twice or
	// reuse the decision if the resolved target changes between attempts.
	var target permissionTarget
	run := func() (any, error) {
		if target.tool == "" {
			resolved, err := r.localTarget(name, a)
			if err != nil {
				return nil, err
			}
			if rejection := r.checkPermission(ctx, c, resolved, staging); rejection != "" {
				return json.RawMessage(rejection), nil
			}
			target = resolved
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if staging {
			return json.RawMessage(r.capture(name, c.Function.Arguments, mcp.CapabilityEdit, "builtin-"+name)), nil
		}
		if builtinCapability(name) != mcp.CapabilityRead && !r.businessAllowed {
			return nil, ErrBusinessLocked
		}
		switch name {
		case "read":
			return r.read(ctx, a, target)
		case "ls":
			return r.ls(ctx, a, target)
		case "glob":
			return r.glob(ctx, a, target)
		case "grep":
			return r.grep(ctx, a, target)
		case "write":
			return r.write(a, target)
		case "edit":
			return r.edit(a, target)
		case "bash":
			return r.bash(ctx, a)
		default:
			return nil, errors.New("unknown tool")
		}
	}
	var result any
	if name == "read" {
		result, err = retryRead(ctx, run)
	} else {
		result, err = run()
	}
	if err != nil {
		return executionError(err)
	}
	b, err := json.Marshal(result)
	if err != nil {
		return ErrorResult(err)
	}
	return string(b)
}

func (r *Registry) executeRemote(ctx context.Context, c deepseek.ToolCall) string {
	version := r.remoteVersion
	if err := r.Validate(c); err != nil {
		return ErrorResult(err)
	}
	if err := ctx.Err(); err != nil {
		return ErrorResult(err)
	}
	route := r.remoteTools[c.Function.Name]
	planning := r.planningAllowed
	capability := route.capability.Capability
	if planning && capability != mcp.CapabilityRead && capability != mcp.CapabilityEdit {
		return planningDenied(capability)
	}
	staging := planning && capability == mcp.CapabilityEdit
	target := permissionTarget{tool: "mcp", value: route.info.Source + "/" + route.info.RemoteName}
	if rejection := r.checkPermission(ctx, c, target, staging); rejection != "" {
		return rejection
	}
	if staging {
		return r.capture(c.Function.Name, c.Function.Arguments, capability, route.capability.Fingerprint)
	}
	if planning != r.planningAllowed {
		return ErrorResult(ErrBusinessLocked)
	}
	if err := ctx.Err(); err != nil {
		return ErrorResult(err)
	}
	if err := r.checkBusinessAllowed(c.Function.Name); err != nil {
		return ErrorResult(err)
	}
	// Approval must not migrate to a replacement registration.
	if version != r.remoteVersion {
		return ErrorResult(errors.New("MCP: registration changed during authorization"))
	}
	result, err := route.client.Call(ctx, c.Function.Name, c.Function.Arguments)
	if err != nil && !result.IsError {
		result = mcp.Result{IsError: true, Error: "call_failed"}
	}
	result.Source = route.info.Source
	// Only an actual remote tool error has model-visible untrusted error text.
	// HTTP/RPC/validation errors carry a local classification, never err.Error().
	if result.IsError && result.Error != "remote_tool_error" {
		result.Text, result.Truncated = "", false
	}
	b, marshalErr := json.Marshal(result)
	if marshalErr != nil {
		b, _ = json.Marshal(mcp.Result{Source: route.info.Source, IsError: true, Error: "invalid_result"})
	}
	return string(b)
}
func inside(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
func (r *Registry) path(raw string, writing bool) (string, error) {
	p := raw
	if !filepath.IsAbs(p) {
		p = filepath.Join(r.Workdir, p)
	}
	p = filepath.Clean(p)
	if !inside(r.Workdir, p) {
		return "", errors.New("path outside workspace")
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil && os.IsNotExist(err) {
		parent := p
		var suffix []string
		for {
			_, e := os.Lstat(parent)
			if e == nil {
				break
			}
			if !os.IsNotExist(e) {
				return "", e
			}
			suffix = append(suffix, filepath.Base(parent))
			next := filepath.Dir(parent)
			if next == parent {
				return "", err
			}
			parent = next
		}
		real, err = filepath.EvalSymlinks(parent)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				real = filepath.Join(real, suffix[i])
			}
		}
	}
	if err != nil {
		return "", err
	}
	if !inside(r.Workdir, real) {
		return "", errors.New("symlink outside workspace")
	}
	if writing && (inside(filepath.Join(r.Workdir, ".pigo"), p) || inside(filepath.Join(r.Workdir, ".pigo"), real)) {
		return "", errors.New("session directory is protected")
	}
	if writing {
		for _, pf := range r.protected {
			if real == pf.path {
				return "", errors.New("protected file")
			}
			info, e := os.Stat(real)
			if e != nil && !os.IsNotExist(e) {
				return "", e
			}
			if e == nil && os.SameFile(pf.info, info) {
				return "", errors.New("protected file")
			}
		}
	}
	return real, nil
}
func readRegular(p string, max int64) ([]byte, error) {
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Verify again before consuming bytes (not a concurrent-adversary sandbox).
	st, err = f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errors.New("file exceeds size limit")
	}
	if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return nil, errors.New("not a UTF-8 text file")
	}
	return b, nil
}
func (r *Registry) read(ctx context.Context, a args, target permissionTarget) (any, error) {
	p, err := r.checkedPath(a, target)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Stream all bytes to validate text; retain only the requested bounded output.
	offset, limit := 1, 2000
	if a.Offset != nil {
		offset = *a.Offset
	}
	if a.Limit != nil {
		limit = *a.Limit
	}
	line := 1
	lines := 0
	truncated := false
	var out strings.Builder
	buf := make([]byte, 32<<10)
	var carry []byte
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, e := f.Read(buf)
		data := append(carry, buf[:n]...)
		carry = nil
		for len(data) > 0 {
			if !utf8.FullRune(data) && e == nil {
				carry = append(carry, data...)
				break
			}
			ch, size := utf8.DecodeRune(data)
			if ch == utf8.RuneError && size == 1 || ch == 0 {
				return nil, errors.New("not a UTF-8 text file")
			}
			part := data[:size]
			data = data[size:]
			if line >= offset {
				if line-offset < limit && out.Len()+len(part) <= MaxOutput && !truncated {
					out.Write(part)
					if lines < line-offset+1 {
						lines = line - offset + 1
					}
				} else {
					truncated = true
				}
			}
			if ch == '\n' {
				line++
			}
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
	}
	return struct {
		Content   string `json:"content"`
		Truncated bool   `json:"truncated"`
		Lines     int    `json:"lines"`
	}{out.String(), truncated, lines}, nil
}
func (r *Registry) write(a args, target permissionTarget) (any, error) {
	p, err := r.checkedPath(a, target)
	if err != nil {
		return nil, err
	}
	if st, e := os.Stat(p); e == nil && !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	} else if e != nil && !os.IsNotExist(e) {
		return nil, e
	}
	if err = os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return nil, err
	}
	if err = os.WriteFile(p, []byte(*a.Content), 0644); err != nil {
		return nil, err
	}
	return map[string]any{"written": len(*a.Content)}, nil
}
func (r *Registry) edit(a args, target permissionTarget) (any, error) {
	p, err := r.checkedPath(a, target)
	if err != nil {
		return nil, err
	}
	b, err := readRegular(p, MaxFile)
	if err != nil {
		return nil, err
	}
	if strings.Count(string(b), *a.Old) != 1 {
		return nil, errEditMatch
	}
	next := strings.Replace(string(b), *a.Old, *a.New, 1)
	if len(next) > MaxFile {
		return nil, errors.New("edited file exceeds 1 MiB")
	}
	if err = os.WriteFile(p, []byte(next), 0644); err != nil {
		return nil, err
	}
	return map[string]any{"edited": true}, nil
}
