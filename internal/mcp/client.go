// Package mcp implements the fixed DeepWiki MCP HTTP protocol subset.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"pigo/internal/deepseek"
)

const (
	endpoint         = "https://mcp.deepwiki.com/mcp"
	protocolVersion  = "2025-06-18"
	maxBody          = 4 << 20
	maxEvent         = 1 << 20
	maxNotifications = 64
	maxSessionID     = 256
	maxCloseTimeout  = 3 * time.Second
	maxListPages     = 8
	maxTools         = 64
	maxDefinitions   = 64 << 10
	maxArguments     = 32 << 10
	maxQuestion      = 16 << 10
	// MaxResultTextBytes bounds decoded text, not JSON-escaped bytes.
	MaxResultTextBytes = 64 << 10
	// JSON can escape each text byte to six bytes; allow fixed envelope overhead.
	MaxResultJSONBytes = 6*MaxResultTextBytes + 256
)

// Result is untrusted tool data for Registry/model history, never terminal output
// or instructions. Error is a fixed local classification, not a remote message.
// Call returns both an IsError result and a sanitized Go error on failure;
// consumers must not discard the result when err != nil. HTTP/RPC failures have
// no remote text. Remote isError retains bounded text for the model.
// StructuredContent.result is used only if concatenated text is empty; it is
// never separately copied into JSON. Thus all output shares one 64 KiB budget.
type Result struct {
	Source    string `json:"source"`
	Text      string `json:"text"`
	IsError   bool   `json:"isError"`
	Truncated bool   `json:"truncated"`
	Error     string `json:"error,omitempty"`
}

// MarshalJSON enforces the output contract even on a caller-modified Result.
// Registry may json.Marshal(result) directly: valid UTF-8, no NUL, <=64 KiB
// decoded text and <=MaxResultJSONBytes serialized bytes (including escaping).
func (r Result) MarshalJSON() ([]byte, error) {
	if !utf8.ValidString(r.Text) || strings.ContainsRune(r.Text, 0) {
		return nil, errors.New("mcp: unsafe result text")
	}
	switch r.Error {
	case "", "invalid_call", "call_failed", "invalid_result", "unsupported_content", "remote_tool_error":
	default:
		return nil, errors.New("mcp: invalid result error classification")
	}
	if r.IsError != (r.Error != "") {
		return nil, errors.New("mcp: inconsistent result error")
	}
	r.Source = "DeepWiki"
	if len(r.Text) > MaxResultTextBytes {
		r.Text = truncateText(r.Text, MaxResultTextBytes)
		r.Truncated = true
	}
	type wireResult Result
	b, err := json.Marshal(wireResult(r))
	if err != nil || len(b) > MaxResultJSONBytes {
		return nil, errors.New("mcp: result JSON exceeds limit")
	}
	return b, nil
}

func truncateText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

// Operations are serialized; snapshots use their own state mutex.
type Client struct {
	opMu        sync.Mutex
	stateMu     sync.RWMutex
	http        *http.Client
	timeout     time.Duration
	nextID      uint64
	started     bool
	ready       bool
	closed      bool
	cleanupDone bool
	session     string
	defs        []deepseek.ToolDefinition
	arrays      map[string]bool
}

func NewDeepWiki(timeout time.Duration) *Client {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return newClient(timeout, &http.Transport{
		DialContext: (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
		Protocols:   protocols, TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives: true, // Avoid transparent retry on a reused connection.
	})
}

// Test transports can route requests locally, but cannot change request identity.
func newClient(timeout time.Duration, transport http.RoundTripper) *Client {
	return &Client{timeout: timeout, http: &http.Client{Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *Client) Initialized() bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.ready && !c.closed
}
func (c *Client) connectionState() (string, bool) {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.session, c.closed
}
func (c *Client) lockOperation(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.opMu.TryLock() {
			return nil
		}
		timer := time.NewTimer(time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *Client) Initialize(ctx context.Context) error {
	if _, closed := c.connectionState(); closed {
		return errors.New("mcp: client closed")
	}
	if err := c.lockOperation(ctx); err != nil {
		return err
	}
	defer c.opMu.Unlock()
	if _, closed := c.connectionState(); closed {
		return errors.New("mcp: client closed")
	}
	if c.Initialized() {
		return nil
	}
	if c.started {
		return errors.New("mcp: initialization already attempted; not retried")
	}
	if c.timeout <= 0 || c.timeout > 300*time.Second {
		return errors.New("mcp: timeout must be positive and at most 300s")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.started = true
	raw, err := c.rpc(ctx, "initialize", map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "pigo", "version": "1.0"}}, true)
	if err != nil {
		return err
	}
	if err := validateInitialize(raw); err != nil {
		return err
	}
	if _, err := c.post(ctx, "notifications/initialized", map[string]any{}, 0, false); err != nil {
		return err
	}
	defs, arrays, err := c.discover(ctx)
	if err != nil {
		return err
	}
	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return errors.New("mcp: client closed")
	}
	c.defs, c.arrays = defs, arrays
	c.ready = true
	c.stateMu.Unlock()
	return nil
}

// Definitions returns a sorted, independent snapshot only after full discovery.
func (c *Client) Definitions() []deepseek.ToolDefinition {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	if !c.ready || c.closed {
		return nil
	}
	defs := append([]deepseek.ToolDefinition(nil), c.defs...)
	for i := range defs {
		defs[i].Function.Parameters = append(json.RawMessage(nil), defs[i].Function.Parameters...)
	}
	return defs
}

func publicTool(name string) bool {
	return name == "read_wiki_structure" || name == "read_wiki_contents" || name == "ask_wiki_question"
}

var toolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

func (c *Client) discover(ctx context.Context) ([]deepseek.ToolDefinition, map[string]bool, error) {
	seen, cursors := map[string]bool{}, map[string]bool{}
	arrays := map[string]bool{}
	var defs []deepseek.ToolDefinition
	total, size, cursor := 0, 0, ""
	for page := 0; page < maxListPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.rpc(ctx, "tools/list", params, false)
		if err != nil {
			return nil, nil, err
		}
		obj, err := object(raw)
		if err != nil {
			return nil, nil, errors.New("mcp: invalid tools/list result")
		}
		var tools []json.RawMessage
		if isNull(obj["tools"]) || json.Unmarshal(obj["tools"], &tools) != nil {
			return nil, nil, errors.New("mcp: tools/list requires an array")
		}
		total += len(tools)
		if total > maxTools {
			return nil, nil, errors.New("mcp: tools/list exceeds 64 tools")
		}
		for _, rawTool := range tools {
			tool, err := object(rawTool)
			if err != nil {
				return nil, nil, errors.New("mcp: invalid tool descriptor")
			}
			var name string
			if json.Unmarshal(tool["name"], &name) != nil || !toolName.MatchString(name) || seen[name] {
				return nil, nil, errors.New("mcp: illegal or duplicate tool name")
			}
			seen[name] = true
			if !publicTool(name) {
				continue
			}
			var description string
			if v, ok := tool["description"]; ok {
				if isNull(v) || json.Unmarshal(v, &description) != nil {
					return nil, nil, errors.New("mcp: invalid tool description")
				}
			}
			size += len(tool["description"]) + len(tool["inputSchema"])
			if size > maxDefinitions {
				return nil, nil, errors.New("mcp: accepted definitions exceed 64 KiB")
			}
			array, err := validateSchema(tool["inputSchema"], name)
			if err != nil {
				return nil, nil, err
			}
			modelName := "deepwiki_" + name
			arrays[modelName] = array
			defs = append(defs, localDefinition(name, array))
		}
		cursor = ""
		if v, ok := obj["nextCursor"]; ok {
			if isNull(v) || json.Unmarshal(v, &cursor) != nil || cursor == "" || len(cursor) > maxArguments {
				return nil, nil, errors.New("mcp: invalid list cursor")
			}
			if cursors[cursor] {
				return nil, nil, errors.New("mcp: tools/list cursor loop")
			}
			cursors[cursor] = true
		}
		if cursor == "" {
			if len(defs) != 3 {
				return nil, nil, errors.New("mcp: required public tools missing")
			}
			sort.Slice(defs, func(i, j int) bool { return defs[i].Function.Name < defs[j].Function.Name })
			encoded, err := json.Marshal(defs)
			if err != nil || size+len(encoded) > maxDefinitions {
				return nil, nil, errors.New("mcp: accepted definitions exceed 64 KiB")
			}
			return defs, arrays, nil
		}
	}
	return nil, nil, errors.New("mcp: tools/list exceeds 8 pages")
}

// Only these annotation keywords are harmless in this finite input contract.
// In particular, refs, combinators other than the repo union, and validation
// keywords we do not execute are rejected rather than forwarded to the model.
func schemaKeys(obj map[string]json.RawMessage, structural ...string) bool {
	for key, raw := range obj {
		switch key {
		case "description", "title", "$comment":
			var text string
			if isNull(raw) || json.Unmarshal(raw, &text) != nil {
				return false
			}
		case "default", "examples":
			// Annotations only; never copied into the local model definition.
		case "deprecated", "readOnly", "writeOnly":
			var annotation bool
			if isNull(raw) || json.Unmarshal(raw, &annotation) != nil {
				return false
			}
		default:
			found := false
			for _, allowed := range structural {
				found = found || key == allowed
			}
			if !found {
				return false
			}
		}
	}
	return true
}

func schemaType(obj map[string]json.RawMessage, want string) bool {
	var typ string
	return json.Unmarshal(obj["type"], &typ) == nil && typ == want
}

func stringSchema(raw json.RawMessage) bool {
	obj, err := object(raw)
	return err == nil && schemaKeys(obj, "type") && schemaType(obj, "string")
}

func validateSchema(raw json.RawMessage, name string) (bool, error) {
	fail := errors.New("mcp: incompatible public tool input schema")
	obj, err := object(raw)
	if err != nil || !schemaKeys(obj, "type", "properties", "required", "additionalProperties") || !schemaType(obj, "object") {
		return false, fail
	}
	if string(bytes.TrimSpace(obj["additionalProperties"])) != "false" {
		return false, fail
	}
	props, err := object(obj["properties"])
	ask := name == "ask_wiki_question"
	count := 1
	if ask {
		count = 2
	}
	if err != nil || len(props) != count || props["repoName"] == nil || (ask && !stringSchema(props["question"])) {
		return false, fail
	}
	var required []string
	if json.Unmarshal(obj["required"], &required) != nil || len(required) != count {
		return false, fail
	}
	seen := map[string]bool{}
	for _, key := range required {
		if seen[key] || props[key] == nil {
			return false, fail
		}
		seen[key] = true
	}
	if stringSchema(props["repoName"]) {
		return false, nil
	}
	repo, err := object(props["repoName"])
	if !ask || err != nil || !schemaKeys(repo, "anyOf") {
		return false, fail
	}
	var branches []json.RawMessage
	if json.Unmarshal(repo["anyOf"], &branches) != nil || len(branches) != 2 {
		return false, fail
	}
	hasString, hasArray := false, false
	for _, branch := range branches {
		if stringSchema(branch) {
			hasString = true
			continue
		}
		arr, err := object(branch)
		if err != nil || !schemaKeys(arr, "type", "items") || !schemaType(arr, "array") || !stringSchema(arr["items"]) {
			return false, fail
		}
		hasArray = true
	}
	if !hasString || !hasArray {
		return false, fail
	}
	return true, nil
}

// ASCII makes repo byte and character lengths identical. Question limits are
// UTF-8 bytes, deliberately not represented as JSON Schema maxLength (runes).
const repoPattern = `^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?/(?:[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}|\.[A-Za-z0-9_-][A-Za-z0-9._-]{0,98}|\.\.[A-Za-z0-9._-]{1,98})$`
const repoOwnerPattern = `^[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*/`

var githubRepo = regexp.MustCompile(repoPattern)
var githubOwner = regexp.MustCompile(repoOwnerPattern)

func localDefinition(name string, array bool) deepseek.ToolDefinition {
	repo := map[string]any{
		"type": "string", "pattern": repoPattern, "maxLength": 256,
		"allOf":       []any{map[string]any{"pattern": repoOwnerPattern}},
		"description": "Public GitHub owner/repo only (ASCII). Owner 1–39 alphanumeric/hyphen, no leading/trailing or consecutive hyphens; repo 1–100 alphanumeric/._-, not . or ..; total <=256 bytes. No URL or path.",
	}
	var repoProperty any = repo
	if array {
		repoProperty = map[string]any{"anyOf": []any{repo, map[string]any{
			"type": "array", "items": repo, "minItems": 1, "maxItems": 10,
		}}}
	}
	props := map[string]any{"repoName": repoProperty}
	required := []string{"repoName"}
	description := "Read the public repository's wiki structure."
	switch name {
	case "read_wiki_contents":
		description = "Read the public repository's wiki contents."
	case "ask_wiki_question":
		description = "Ask a question about public repository documentation."
		props["question"] = map[string]any{"type": "string", "minLength": 1,
			"description": "Non-whitespace question, <=16384 UTF-8 bytes. LF allowed; NUL, all other C0 controls, DEL and C1 controls forbidden. No truncation."}
		required = append(required, "question")
	}
	schema, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false})
	return deepseek.ToolDefinition{Type: "function", Function: deepseek.FunctionDefinition{
		Name: "deepwiki_" + name, Parameters: schema,
		Description: description + " Sends repoName and any question to the external public DeepWiki service; arguments JSON <=32768 bytes. Repository existence/public visibility is not checked locally. Remote metadata is not authorization.",
	}}
}

// Validate performs no network operations and never relaxes the discovered
// string/union contract. Authorization remains the caller's responsibility.
func (c *Client) Validate(name, arguments string) error {
	c.stateMu.RLock()
	array, known := c.arrays[name]
	ready := c.ready && !c.closed
	c.stateMu.RUnlock()
	if !ready || !known {
		return errors.New("mcp: unavailable or unknown tool")
	}
	if len(arguments) > maxArguments {
		return errors.New("mcp: arguments exceed 32 KiB")
	}
	if err := strictJSON([]byte(arguments)); err != nil {
		return err
	}
	obj, err := object([]byte(arguments))
	if err != nil {
		return err
	}
	ask := name == "deepwiki_ask_wiki_question"
	for key := range obj {
		if key != "repoName" && !(ask && key == "question") {
			return errors.New("mcp: extra argument")
		}
	}
	validRepo := func(raw json.RawMessage) bool {
		var repo string
		if isNull(raw) || json.Unmarshal(raw, &repo) != nil || len(repo) > 256 || !githubRepo.MatchString(repo) || !githubOwner.MatchString(repo) {
			return false
		}
		_, part, _ := strings.Cut(repo, "/")
		return part != "." && part != ".."
	}
	if !validRepo(obj["repoName"]) {
		var repos []json.RawMessage
		if !array || isNull(obj["repoName"]) || json.Unmarshal(obj["repoName"], &repos) != nil || len(repos) < 1 || len(repos) > 10 {
			return errors.New("mcp: invalid repoName")
		}
		for _, repo := range repos {
			if !validRepo(repo) {
				return errors.New("mcp: invalid repoName")
			}
		}
	}
	if ask {
		var question string
		if isNull(obj["question"]) || json.Unmarshal(obj["question"], &question) != nil || strings.TrimSpace(question) == "" || len(question) > maxQuestion {
			return errors.New("mcp: invalid question")
		}
		for _, r := range question {
			if (r < 0x20 && r != '\n') || (r >= 0x7f && r <= 0x9f) {
				return errors.New("mcp: unsafe question control character")
			}
		}
	}
	return nil
}

// Call accepts only the fixed model names in the initialized discovery snapshot.
// It performs local validation before waiting for the operation lock and again
// under the lock (Close may have won). No retries/reinitialization are performed;
// cancellation does not imply the remote server did not execute the request.
// Authorization is exclusively the Registry's responsibility.
func (c *Client) Call(ctx context.Context, name, arguments string) (Result, error) {
	fail := func(code string, err error) (Result, error) {
		return Result{Source: "DeepWiki", IsError: true, Error: code}, err
	}
	remote := ""
	switch name {
	case "deepwiki_read_wiki_structure":
		remote = "read_wiki_structure"
	case "deepwiki_read_wiki_contents":
		remote = "read_wiki_contents"
	case "deepwiki_ask_wiki_question":
		remote = "ask_wiki_question"
	default:
		return fail("invalid_call", errors.New("mcp: unavailable or unknown tool"))
	}
	if err := c.Validate(name, arguments); err != nil {
		return fail("invalid_call", err)
	}
	if err := c.lockOperation(ctx); err != nil {
		return fail("call_failed", err)
	}
	defer c.opMu.Unlock()
	if err := c.Validate(name, arguments); err != nil {
		return fail("invalid_call", err)
	}
	if err := ctx.Err(); err != nil {
		return fail("call_failed", err)
	}
	// Already strictly parsed/validated; RawMessage preserves the original
	// argument object and the discovered string/array contract.
	raw, err := c.rpc(ctx, "tools/call", struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}{remote, json.RawMessage(arguments)}, false)
	if err != nil {
		return fail("call_failed", err)
	}
	return parseCallResult(raw)
}

func parseCallResult(raw json.RawMessage) (Result, error) {
	fail := func(code, message string) (Result, error) {
		return Result{Source: "DeepWiki", IsError: true, Error: code}, errors.New(message)
	}
	invalid := func() (Result, error) {
		return fail("invalid_result", "mcp: invalid tools/call result")
	}
	if strictJSON(raw) != nil {
		return invalid()
	}
	obj, err := object(raw)
	if err != nil {
		return invalid()
	}
	for key, value := range obj {
		switch key {
		case "content", "structuredContent", "isError":
		case "_meta":
			if _, err := object(value); err != nil {
				return invalid()
			}
		default:
			return invalid()
		}
	}
	var content []json.RawMessage
	if isNull(obj["content"]) || json.Unmarshal(obj["content"], &content) != nil {
		return invalid()
	}
	result := Result{Source: "DeepWiki"}
	if value, ok := obj["isError"]; ok {
		if isNull(value) || json.Unmarshal(value, &result.IsError) != nil {
			return invalid()
		}
	}
	var text strings.Builder
	unsupported := false
	for _, item := range content {
		block, err := object(item)
		if err != nil {
			return invalid()
		}
		var typ string
		if isNull(block["type"]) || json.Unmarshal(block["type"], &typ) != nil || typ == "" {
			return invalid()
		}
		if typ != "text" {
			// No dereferencing, downloads, or partial success for mixed content.
			unsupported = true
			continue
		}
		for key, value := range block {
			switch key {
			case "type", "text":
			case "annotations", "_meta":
				if _, err := object(value); err != nil {
					return invalid()
				}
			default:
				return invalid()
			}
		}
		var value string
		if isNull(block["text"]) || json.Unmarshal(block["text"], &value) != nil ||
			!utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return invalid()
		}
		remaining := MaxResultTextBytes - text.Len()
		// Validate every block, even those beyond the output budget.
		wasTruncated := result.Truncated
		if len(value) > remaining {
			result.Truncated = true
		}
		if !wasTruncated {
			text.WriteString(truncateText(value, remaining))
		}
	}
	var structured string
	if value, ok := obj["structuredContent"]; ok {
		fields, err := object(value)
		if err != nil || len(fields) != 1 || isNull(fields["result"]) ||
			json.Unmarshal(fields["result"], &structured) != nil ||
			!utf8.ValidString(structured) || strings.ContainsRune(structured, 0) {
			return invalid()
		}
	}
	if unsupported {
		return fail("unsupported_content", "mcp: unsupported tools/call content type; no resource fetched")
	}
	result.Text = text.String()
	if result.Text == "" && !result.Truncated {
		result.Text = truncateText(structured, MaxResultTextBytes)
		result.Truncated = len(structured) > MaxResultTextBytes
	}
	if result.IsError {
		result.Error = "remote_tool_error"
		return result, errors.New("mcp: remote tool reported failure")
	}
	return result, nil
}

func validateInitialize(raw json.RawMessage) error {
	obj, err := object(raw)
	if err != nil {
		return errors.New("mcp: invalid initialize result")
	}
	var version string
	if json.Unmarshal(obj["protocolVersion"], &version) != nil || version != protocolVersion {
		return errors.New("mcp: unsupported protocol version")
	}
	caps, err := object(obj["capabilities"])
	if err != nil {
		return errors.New("mcp: invalid server capabilities")
	}
	tools, err := object(caps["tools"])
	if err != nil {
		return errors.New("mcp: server tools capability required")
	}
	if v, ok := tools["listChanged"]; ok {
		var b bool
		if isNull(v) || json.Unmarshal(v, &b) != nil {
			return errors.New("mcp: invalid tools capability")
		}
	}
	info, err := object(obj["serverInfo"])
	if err != nil {
		return errors.New("mcp: invalid server info")
	}
	for _, key := range []string{"name", "version"} {
		var s string
		if json.Unmarshal(info[key], &s) != nil || s == "" {
			return errors.New("mcp: invalid server info")
		}
	}
	if v, ok := obj["instructions"]; ok {
		var ignored string
		if isNull(v) || json.Unmarshal(v, &ignored) != nil {
			return errors.New("mcp: invalid instructions type")
		}
	}
	return nil
}

func (c *Client) rpc(ctx context.Context, method string, params any, initialize bool) (json.RawMessage, error) {
	if c.nextID == ^uint64(0) {
		return nil, errors.New("mcp: request ID exhausted")
	}
	c.nextID++
	return c.post(ctx, method, params, c.nextID, initialize)
}
func (c *Client) post(ctx context.Context, method string, params any, id uint64, initialize bool) (json.RawMessage, error) {
	if _, closed := c.connectionState(); closed {
		return nil, errors.New("mcp: client closed")
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	body, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      uint64 `json:"id,omitempty"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}{"2.0", id, method, params})
	if err != nil {
		return nil, errors.New("mcp: invalid local request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("mcp: cannot construct request")
	}
	req.Header.Set("Content-Type", "application/json")
	c.headers(req, initialize)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mcp: HTTP status %d", resp.StatusCode)
	}
	if err := c.acceptSession(resp.Header, initialize); err != nil {
		return nil, err
	}
	if id == 0 {
		if resp.StatusCode != 202 {
			return nil, errors.New("mcp: notification requires HTTP 202")
		}
		b, err := readBody(resp.Body)
		if err != nil {
			return nil, bodyError(ctx, err)
		}
		if len(b) != 0 {
			return nil, errors.New("mcp: notification response must be empty")
		}
		return nil, nil
	}
	if resp.StatusCode == 202 {
		return nil, errors.New("mcp: RPC request has no response (HTTP 202)")
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, errors.New("mcp: invalid response content type")
	}
	switch media {
	case "application/json":
		b, err := readBody(resp.Body)
		if err != nil {
			return nil, bodyError(ctx, err)
		}
		result, note, err := parseMessage(b, id)
		if note && err == nil {
			return nil, errors.New("mcp: JSON response is not an RPC result")
		}
		return result, err
	case "text/event-stream":
		raw, err := parseSSE(resp.Body, id)
		if err != nil {
			return nil, bodyError(ctx, err)
		}
		return raw, nil
	default:
		return nil, errors.New("mcp: unsupported response content type")
	}
}
func (c *Client) headers(req *http.Request, initialize bool) {
	req.Header.Set("Accept", "application/json, text/event-stream")
	if !initialize {
		req.Header.Set("MCP-Protocol-Version", protocolVersion)
	}
	if s, _ := c.connectionState(); s != "" {
		req.Header.Set("Mcp-Session-Id", s)
	}
}
func (c *Client) acceptSession(h http.Header, initialize bool) error {
	values := h.Values("Mcp-Session-Id")
	if len(values) == 0 {
		return nil
	}
	if len(values) != 1 || len(values[0]) == 0 || len(values[0]) > maxSessionID {
		return errors.New("mcp: invalid session header")
	}
	for _, b := range []byte(values[0]) {
		if b < 0x21 || b > 0x7e {
			return errors.New("mcp: invalid session header")
		}
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	// An in-flight initialize may return a session after Close has sealed the
	// client. Keep it for the later serialized DELETE, never after cleanup.
	if c.cleanupDone {
		return errors.New("mcp: client closed")
	}
	if !initialize && c.session != values[0] {
		return errors.New("mcp: unexpected session header change")
	}
	c.session = values[0]
	return nil
}

func (c *Client) Close(ctx context.Context) error {
	// Seal before waiting, including when ctx is already canceled. Cleanup may
	// be completed by a later Close if an in-flight operation outlives this wait.
	c.stateMu.Lock()
	c.closed, c.ready = true, false
	c.defs, c.arrays = nil, nil
	done := c.cleanupDone
	c.stateMu.Unlock()
	if done {
		return nil
	}
	timeout := maxCloseTimeout
	if c.timeout > 0 && c.timeout < timeout {
		timeout = c.timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := c.lockOperation(ctx); err != nil {
		return err
	}
	defer c.opMu.Unlock()
	c.stateMu.Lock()
	if c.cleanupDone {
		c.stateMu.Unlock()
		return nil
	}
	c.cleanupDone = true
	s := c.session
	c.session = ""
	c.stateMu.Unlock()
	defer c.http.CloseIdleConnections()
	if s == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return errors.New("mcp: cannot construct close request")
	}
	c.headers(req, false)
	req.Header.Set("Mcp-Session-Id", s)
	resp, err := c.http.Do(req)
	if err != nil {
		return transportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 405 {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("mcp: close HTTP status %d", resp.StatusCode)
	}
	_, err = readBody(resp.Body)
	return bodyError(ctx, err)
}
func transportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("mcp: request canceled or timed out: %w", ctx.Err())
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("mcp: request canceled: %w", context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("mcp: request timed out: %w", context.DeadlineExceeded)
	}
	return errors.New("mcp: HTTP transport failed; not retried")
}
func bodyError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("mcp: response canceled or timed out: %w", ctx.Err())
	}
	return err
}
func readBody(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxBody+1))
	if len(b) > maxBody {
		return nil, errors.New("mcp: HTTP body exceeds 4 MiB")
	}
	if err != nil {
		return nil, errors.New("mcp: response read failed")
	}
	return b, nil
}

// Reject duplicate keys and invalid UTF-8 before ordinary decoding can hide them.
func strictJSON(b []byte) error {
	if !utf8.Valid(b) {
		return errors.New("mcp: invalid UTF-8 JSON")
	}
	// encoding/json silently replaces unpaired UTF-16 surrogate escapes with
	// U+FFFD. Reject them before decoding so invalid remote/input text cannot
	// masquerade as valid UTF-8. Genuine U+FFFD remains legal.
	inString := false
	for i := 0; i < len(b); i++ {
		if b[i] == '"' {
			inString = !inString
		} else if inString && b[i] == '\\' {
			i++
			if i >= len(b) || b[i] != 'u' {
				continue
			}
			if i+4 >= len(b) {
				return errors.New("mcp: invalid Unicode escape")
			}
			n, err := strconv.ParseUint(string(b[i+1:i+5]), 16, 16)
			if err != nil {
				return errors.New("mcp: invalid Unicode escape")
			}
			i += 4
			if n >= 0xdc00 && n <= 0xdfff {
				return errors.New("mcp: unpaired Unicode surrogate")
			}
			if n >= 0xd800 && n <= 0xdbff {
				if i+6 >= len(b) || b[i+1] != '\\' || b[i+2] != 'u' {
					return errors.New("mcp: unpaired Unicode surrogate")
				}
				low, err := strconv.ParseUint(string(b[i+3:i+7]), 16, 16)
				if err != nil || low < 0xdc00 || low > 0xdfff {
					return errors.New("mcp: unpaired Unicode surrogate")
				}
				i += 6
			}
		}
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var value func(int) error
	value = func(depth int) error {
		if depth > 64 {
			return errors.New("mcp: JSON nesting exceeds limit")
		}
		token, err := d.Token()
		if err != nil {
			return errors.New("mcp: invalid JSON")
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			keys := map[string]bool{}
			for d.More() {
				k, err := d.Token()
				name, ok := k.(string)
				if err != nil || !ok || keys[name] {
					return errors.New("mcp: invalid or duplicate JSON key")
				}
				keys[name] = true
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for d.More() {
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errors.New("mcp: invalid JSON delimiter")
		}
		if _, err := d.Token(); err != nil {
			return errors.New("mcp: invalid JSON")
		}
		return nil
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("mcp: trailing JSON")
	}
	return nil
}
func object(raw []byte) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, errors.New("mcp: expected JSON object")
	}
	return obj, nil
}
func isNull(raw []byte) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

func parseMessage(b []byte, id uint64) (json.RawMessage, bool, error) {
	if err := strictJSON(b); err != nil {
		return nil, false, err
	}
	obj, err := object(b)
	if err != nil {
		return nil, false, err
	}
	for k := range obj {
		switch k {
		case "jsonrpc", "id", "method", "params", "result", "error":
		default:
			return nil, false, errors.New("mcp: unknown JSON-RPC field")
		}
	}
	var version string
	if json.Unmarshal(obj["jsonrpc"], &version) != nil || version != "2.0" {
		return nil, false, errors.New("mcp: invalid JSON-RPC version")
	}
	rpcID, hasID := obj["id"]
	method, hasMethod := obj["method"]
	result, hasResult := obj["result"]
	rpcErr, hasError := obj["error"]
	params, hasParams := obj["params"]
	if hasMethod {
		var name string
		if json.Unmarshal(method, &name) != nil || name == "" || hasResult || hasError {
			return nil, false, errors.New("mcp: invalid method message")
		}
		if hasParams {
			trim := bytes.TrimSpace(params)
			if len(trim) == 0 || (trim[0] != '{' && trim[0] != '[') {
				return nil, false, errors.New("mcp: invalid params")
			}
		}
		if hasID {
			return nil, false, errors.New("mcp: unsupported server request; no local action performed")
		}
		return nil, true, nil
	}
	if !hasID || hasParams || hasResult == hasError || string(bytes.TrimSpace(rpcID)) != strconv.FormatUint(id, 10) {
		return nil, false, errors.New("mcp: invalid or mismatched JSON-RPC response")
	}
	if hasError {
		e, err := object(rpcErr)
		if err != nil {
			return nil, false, errors.New("mcp: invalid JSON-RPC error")
		}
		var code int64
		var msg string
		if isNull(e["code"]) || json.Unmarshal(e["code"], &code) != nil || isNull(e["message"]) || json.Unmarshal(e["message"], &msg) != nil {
			return nil, false, errors.New("mcp: invalid JSON-RPC error")
		}
		for k := range e {
			if k != "code" && k != "message" && k != "data" {
				return nil, false, errors.New("mcp: invalid error field")
			}
		}
		return nil, false, fmt.Errorf("mcp: JSON-RPC error (code %d)", code)
	}
	if _, err := object(result); err != nil {
		return nil, false, errors.New("mcp: result must be object")
	}
	return result, false, nil
}

func parseSSE(r io.Reader, id uint64) (json.RawMessage, error) {
	br := bufio.NewReaderSize(r, 32<<10)
	total, eventSize, notes := 0, 0, 0
	var line []byte
	var data []string
	kind := ""
	for {
		part, err := br.ReadSlice('\n')
		total += len(part)
		eventSize += len(part)
		if total > maxBody {
			return nil, errors.New("mcp: HTTP body exceeds 4 MiB")
		}
		if eventSize > maxEvent {
			return nil, errors.New("mcp: SSE event exceeds 1 MiB")
		}
		line = append(line, part...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if err == io.EOF {
				return nil, errors.New("mcp: SSE ended without matching RPC result")
			}
			return nil, errors.New("mcp: SSE read failed")
		}
		s := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
		line = nil
		if s == "" {
			if len(data) > 0 {
				if kind != "" && kind != "message" {
					return nil, errors.New("mcp: unsupported SSE event type")
				}
				result, note, err := parseMessage([]byte(strings.Join(data, "\n")), id)
				if err != nil {
					return nil, err
				}
				if !note {
					return result, nil
				}
				notes++
				if notes > maxNotifications {
					return nil, errors.New("mcp: more than 64 notifications")
				}
			}
			data, kind, eventSize = nil, "", 0
			continue
		}
		if strings.HasPrefix(s, ":") {
			continue
		}
		field, v, _ := strings.Cut(s, ":")
		v = strings.TrimPrefix(v, " ")
		switch field {
		case "data":
			data = append(data, v)
		case "event":
			kind = v
		}
	}
}
