package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// MCPServer is a validated, process-local connection configuration.
type MCPServer struct {
	ID       string
	Type     string
	URL      string
	Timeout  time.Duration
	Headers  map[string]string `json:"-"`
	Command  string
	Args     []string          `json:"-"`
	Env      map[string]string `json:"-"`
	Cwd      string            `json:"-"`
	Workdir  string            `json:"-"`
	Disabled bool
}

var serverID = regexp.MustCompile(`^[a-z][a-z0-9_]{0,23}$`)
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func ValidServerID(id string) bool { return serverID.MatchString(id) }

// LoadMCP never includes input values or underlying filesystem/decoder errors
// in diagnostics: these may contain authentication material.
func LoadMCP(path string, explicit bool) ([]MCPServer, error) {
	fail := func(field, reason string) error { return fmt.Errorf("mcp.%s: %s", field, reason) }
	st, err := os.Stat(path)
	if os.IsNotExist(err) && !explicit {
		return nil, nil
	}
	if err != nil {
		return nil, fail("config", "cannot read file")
	}
	if !st.Mode().IsRegular() {
		return nil, fail("config", "must be a regular file")
	}
	if st.Size() > 256<<10 {
		return nil, fail("config", "exceeds 256 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fail("config", "cannot read file")
	}
	defer f.Close()
	st, err = f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, fail("config", "must be a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, (256<<10)+1))
	if err != nil || len(b) > 256<<10 {
		return nil, fail("config", "cannot read file or exceeds 256 KiB")
	}
	if StrictJSON(b) != nil {
		return nil, fail("config", "invalid JSON, duplicate key, encoding, or nesting")
	}
	root, err := configObject(b)
	if err != nil || len(root) != 1 || root["mcpServers"] == nil {
		return nil, fail("config", "requires only mcpServers")
	}
	servers, err := configObject(root["mcpServers"])
	if err != nil || len(servers) > 8 {
		return nil, fail("mcpServers", "requires an object with at most 8 services")
	}
	ids := make([]string, 0, len(servers))
	for id := range servers {
		if !ValidServerID(id) {
			return nil, fail("mcpServers", "invalid service ID")
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	result := make([]MCPServer, 0, len(ids))
	for _, id := range ids {
		field := "mcpServers." + id
		obj, err := configObject(servers[id])
		if err != nil {
			return nil, fail(field, "requires an object")
		}
		s := MCPServer{ID: id, Timeout: 60 * time.Second}
		var hasType, hasURL, hasCommand bool
		for key, raw := range obj {
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return nil, fail(field, "null fields are not allowed")
			}
			switch key {
			case "type":
				hasType = true
				err = json.Unmarshal(raw, &s.Type)
			case "url":
				hasURL = true
				err = json.Unmarshal(raw, &s.URL)
			case "timeout":
				var text string
				err = json.Unmarshal(raw, &text)
				if err == nil {
					s.Timeout, err = time.ParseDuration(text)
				}
			case "disabled":
				err = json.Unmarshal(raw, &s.Disabled)
			case "headers":
				var headers map[string]json.RawMessage
				headers, err = configObject(raw)
				s.Headers = make(map[string]string, len(headers))
				for name, value := range headers {
					var text string
					if bytes.Equal(bytes.TrimSpace(value), []byte("null")) || json.Unmarshal(value, &text) != nil {
						return nil, fail(field+".headers", "requires string values")
					}
					s.Headers[name] = text
				}
			case "command":
				hasCommand = true
				err = json.Unmarshal(raw, &s.Command)
			case "cwd":
				err = json.Unmarshal(raw, &s.Cwd)
			case "args":
				err = json.Unmarshal(raw, &s.Args)
				if err == nil && s.Args == nil {
					err = errors.New("args requires an array")
				}
			case "env":
				var values map[string]json.RawMessage
				values, err = configObject(raw)
				s.Env = make(map[string]string, len(values))
				for name, value := range values {
					var text string
					if bytes.Equal(bytes.TrimSpace(value), []byte("null")) || json.Unmarshal(value, &text) != nil {
						return nil, fail(field+".env", "requires string values")
					}
					s.Env[name] = text
				}
			default:
				return nil, fail(field, "unknown field")
			}
			if err != nil {
				// Do not interpolate an untrusted field name.
				return nil, fail(field, "invalid field type or value")
			}
		}
		if !hasType {
			if hasCommand && !hasURL {
				s.Type = "stdio"
			} else {
				return nil, fail(field, "type must be http or stdio")
			}
		}
		if err := ValidateMCPServer(s); err != nil {
			return nil, fail(field, err.Error())
		}
		result = append(result, s)
	}
	return result, nil
}

func ValidateMCPServer(s MCPServer) error {
	if !ValidServerID(s.ID) {
		return errors.New("invalid service ID")
	}
	if s.Timeout <= 0 || s.Timeout > 300*time.Second {
		return errors.New("timeout must be >0 and <=300s")
	}
	switch s.Type {
	case "http":
		if s.Command != "" || s.Args != nil || s.Env != nil || s.Cwd != "" {
			return errors.New("http service cannot set command, args, env, or cwd")
		}
		if ValidateURL(s.URL) != nil || strings.ContainsAny(s.URL, "?#") {
			return errors.New("url requires HTTPS or loopback HTTP without userinfo, query, or fragment")
		}
		u, err := url.Parse(s.URL)
		if err != nil || u.Hostname() == "" {
			return errors.New("url requires a valid host")
		}
		if port := u.Port(); port != "" {
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 {
				return errors.New("url requires a valid port")
			}
		}
		if len(s.Headers) > 32 {
			return errors.New("headers exceed 32 entries")
		}
		seen, size := map[string]bool{}, 0
		for name, value := range s.Headers {
			key := strings.ToLower(name)
			switch key {
			case "host", "content-length", "connection", "transfer-encoding", "content-type", "accept",
				"mcp-protocol-version", "mcp-session-id", "te", "trailer", "upgrade", "proxy-connection":
				return errors.New("headers contain a reserved name")
			}
			if !headerName.MatchString(name) || seen[key] || strings.ContainsAny(value, "\r\n") {
				return errors.New("headers contain an invalid or duplicate name or value")
			}
			for _, ch := range []byte(value) {
				if ch == 0x7f || ch < 0x20 && ch != '\t' {
					return errors.New("headers contain an invalid value")
				}
			}
			seen[key] = true
			size += len(name) + len(value)
		}
		if size > 16<<10 {
			return errors.New("headers exceed 16 KiB")
		}
		return nil
	case "stdio":
		if s.URL != "" || s.Headers != nil {
			return errors.New("stdio service cannot set url or headers")
		}
		if s.Command == "" || len(s.Command) > 4096 || !utf8.ValidString(s.Command) ||
			strings.TrimSpace(s.Command) == "" || strings.ContainsAny(s.Command, "\x00\r\n") {
			return errors.New("command requires a bounded non-empty string without NUL or newlines")
		}
		if len(s.Args) > 64 {
			return errors.New("args exceed 64 entries")
		}
		total := 0
		for _, arg := range s.Args {
			if len(arg) > 16<<10 || !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
				return errors.New("args contain an invalid or oversized value")
			}
			total += len(arg)
		}
		if total > 32<<10 {
			return errors.New("args exceed 32 KiB")
		}
		if len(s.Env) > 64 {
			return errors.New("env exceed 64 entries")
		}
		envSize := 0
		for name, value := range s.Env {
			if !envName.MatchString(name) || len(name) > 256 {
				return errors.New("env contains an invalid name")
			}
			if len(value) > 16<<10 || !utf8.ValidString(value) || !validEnvValue(value) {
				return errors.New("env contains an invalid or oversized value")
			}
			envSize += len(name) + len(value)
		}
		if envSize > 32<<10 {
			return errors.New("env exceeds 32 KiB")
		}
		if s.Cwd != "" {
			if len(s.Cwd) > 4096 || !utf8.ValidString(s.Cwd) || strings.TrimSpace(s.Cwd) == "" ||
				strings.ContainsAny(s.Cwd, "\x00\r\n") {
				return errors.New("cwd requires a bounded path without NUL or newlines")
			}
			if filepath.IsAbs(s.Cwd) {
				if s.Workdir == "" || !filepath.IsAbs(s.Workdir) {
					return errors.New("cwd must be relative to workdir")
				}
				rel, err := filepath.Rel(s.Workdir, filepath.Clean(s.Cwd))
				if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return errors.New("cwd must stay within workdir")
				}
			} else {
				clean := filepath.Clean(s.Cwd)
				if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
					return errors.New("cwd must stay within workdir")
				}
			}
		}
		return nil
	default:
		return errors.New("type must be http or stdio")
	}
}

func validEnvValue(value string) bool {
	for _, ch := range []byte(value) {
		if ch == 0x7f || (ch < 0x20 && ch != '\t' && ch != '\r' && ch != '\n') {
			return false
		}
	}
	return true
}

// ResolveMCPCwd resolves a configured relative cwd inside workdir.
func ResolveMCPCwd(workdir, cwd string) (string, error) {
	if cwd == "" {
		return "", nil
	}
	clean := filepath.Clean(cwd)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("cwd must stay within workdir")
	}
	joined := filepath.Join(workdir, clean)
	rel, err := filepath.Rel(workdir, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("cwd must stay within workdir")
	}
	if real, err := filepath.EvalSymlinks(joined); err == nil {
		rel, err := filepath.Rel(workdir, real)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", errors.New("cwd must stay within workdir")
		}
		return real, nil
	} else if !os.IsNotExist(err) {
		return "", errors.New("cwd cannot be resolved")
	}
	return joined, nil
}

func configObject(raw []byte) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, errors.New("expected object")
	}
	return obj, nil
}

// StrictJSON validates encoding, duplicate keys, depth and a single JSON value.
// It is shared with the protocol boundary; it never returns untrusted text.
func StrictJSON(b []byte) error {
	fail := errors.New("invalid JSON encoding, structure, or duplicate key")
	if !utf8.Valid(b) {
		return fail
	}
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
				return fail
			}
			n, err := strconv.ParseUint(string(b[i+1:i+5]), 16, 16)
			if err != nil {
				return fail
			}
			i += 4
			if n >= 0xdc00 && n <= 0xdfff {
				return fail
			}
			if n >= 0xd800 && n <= 0xdbff {
				if i+6 >= len(b) || b[i+1] != '\\' || b[i+2] != 'u' {
					return fail
				}
				low, err := strconv.ParseUint(string(b[i+3:i+7]), 16, 16)
				if err != nil || low < 0xdc00 || low > 0xdfff {
					return fail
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
			return fail
		}
		t, err := d.Token()
		if err != nil {
			return fail
		}
		delim, ok := t.(json.Delim)
		if !ok {
			return nil
		}
		keys := map[string]bool{}
		for d.More() {
			if delim == '{' {
				k, err := d.Token()
				name, ok := k.(string)
				if err != nil || !ok || keys[name] {
					return fail
				}
				keys[name] = true
			}
			if err := value(depth + 1); err != nil {
				return err
			}
		}
		end, err := d.Token()
		if err != nil || delim == '{' && end != json.Delim('}') || delim == '[' && end != json.Delim(']') {
			return fail
		}
		return nil
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fail
	}
	return nil
}
