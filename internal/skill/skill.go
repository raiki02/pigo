// Package skill loads bounded project-local Skill metadata, not Skill bodies.
package skill

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

const (
	maxFrontmatter = 16 * 1024
	maxName        = 64
	maxDescription = 1024
	maxEntries     = 256
	maxSkills      = 64
	maxIndex       = 32 * 1024
)

type entry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Path        string `json:"path"`
}

var (
	namePattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	keyPattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
)

// metadataLine deliberately does not buffer ahead: even a one-byte body must
// remain unread. The budget includes the BOM, delimiters and line endings.
func metadataLine(r io.Reader, remaining *int) (string, error) {
	var b []byte
	for *remaining > 0 {
		var one [1]byte
		n, err := io.ReadFull(r, one[:])
		if n == 1 {
			*remaining--
			if one[0] == '\n' {
				return strings.TrimSuffix(string(b), "\r"), nil
			}
			b = append(b, one[0])
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(b) > 0 {
				return string(b), nil
			}
			return "", err
		}
	}
	// Only an exact delimiter can close at the budget without a newline.
	// A following byte belongs to that line, not the body, and is over budget.
	if string(b) == "---" {
		var one [1]byte
		if n, err := io.ReadFull(r, one[:]); n == 0 {
			if errors.Is(err, io.EOF) {
				return string(b), nil
			}
			return "", err
		}
	}
	return "", fmt.Errorf("frontmatter exceeds %d bytes", maxFrontmatter)
}

func parseFrontmatter(r io.Reader) (entry, error) {
	var result entry
	remaining := maxFrontmatter
	line, err := metadataLine(r, &remaining)
	if err != nil {
		return entry{}, fmt.Errorf("opening frontmatter: %w", err)
	}
	if strings.TrimPrefix(line, "\ufeff") != "---" {
		return entry{}, errors.New("file must start with an independent --- line")
	}
	seen := make(map[string]bool)
	for {
		line, err = metadataLine(r, &remaining)
		if err != nil {
			return entry{}, fmt.Errorf("unclosed frontmatter: %w", err)
		}
		if line == "---" {
			break
		}
		if !utf8.ValidString(line) {
			return entry{}, errors.New("metadata is not valid UTF-8")
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			return entry{}, errors.New("indented or nested metadata is unsupported")
		}
		key, raw, ok := strings.Cut(line, ":")
		if !ok || !keyPattern.MatchString(key) {
			return entry{}, errors.New("expected a simple key: value")
		}
		value, err := scalar(raw)
		if err != nil {
			return entry{}, fmt.Errorf("%s: %w", key, err)
		}
		if key != "name" && key != "description" {
			continue
		}
		if seen[key] {
			return entry{}, fmt.Errorf("duplicate %s", key)
		}
		seen[key] = true
		if key == "name" {
			result.Name = value
		} else {
			result.Description = value
		}
	}
	if !seen["name"] || !seen["description"] {
		return entry{}, errors.New("name and description are required")
	}
	if len(result.Name) > maxName || !namePattern.MatchString(result.Name) {
		return entry{}, errors.New("name must match [a-z0-9]+(-[a-z0-9]+)* and be at most 64 bytes")
	}
	if len(result.Description) > maxDescription {
		return entry{}, errors.New("description exceeds 1024 bytes")
	}
	return result, nil
}

// scalar accepts strings only, not general YAML. Comments after a quoted
// string require whitespace; bare # is a comment only after whitespace.
func scalar(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("empty string")
	}
	var value string
	switch raw[0] {
	case '"':
		end := 1
		for end < len(raw) {
			if raw[end] == '\\' {
				end += 2
				continue
			}
			if raw[end] == '"' {
				break
			}
			end++
		}
		if end >= len(raw) || !commentTail(raw[end+1:]) {
			return "", errors.New("invalid double-quoted string")
		}
		if err := json.Unmarshal([]byte(raw[:end+1]), &value); err != nil {
			return "", fmt.Errorf("invalid JSON string: %w", err)
		}
	case '\'':
		var b strings.Builder
		end := 1
		for end < len(raw) {
			if raw[end] != '\'' {
				b.WriteByte(raw[end])
				end++
				continue
			}
			if end+1 < len(raw) && raw[end+1] == '\'' {
				b.WriteByte('\'')
				end += 2
				continue
			}
			break
		}
		if end >= len(raw) || !commentTail(raw[end+1:]) {
			return "", errors.New("invalid single-quoted string")
		}
		value = b.String()
	default:
		for i := 0; i < len(raw); i++ {
			if raw[i] == '#' && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t') {
				raw = strings.TrimSpace(raw[:i])
				break
			}
		}
		if raw == "" || strings.ContainsAny(raw[:1], "|>[]{}&*!%@`") ||
			strings.HasPrefix(raw, "- ") || strings.HasPrefix(raw, "? ") ||
			strings.HasPrefix(raw, ": ") || strings.Contains(raw, ": ") ||
			strings.Contains(raw, ":\t") || strings.HasSuffix(raw, ":") {
			return "", errors.New("complex YAML values are unsupported")
		}
		value = raw
	}
	if strings.TrimSpace(value) == "" || !utf8.ValidString(value) {
		return "", errors.New("string must be nonempty valid UTF-8")
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return "", errors.New("control characters are forbidden")
		}
	}
	return value, nil
}

func commentTail(tail string) bool {
	return tail == "" || ((tail[0] == ' ' || tail[0] == '\t') &&
		(strings.TrimSpace(tail) == "" || strings.HasPrefix(strings.TrimSpace(tail), "#")))
}

// LoadIndex discovers only .pigo/skills/<directory>/SKILL.md under the real root.
// No partial index is returned on error. It is intended for trusted local
// workspaces, not as a sandbox against malicious concurrent directory changes.
func LoadIndex(root string) (string, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return "", pathError(".", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", pathError(".", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", pathError(".", err)
	}
	if !info.IsDir() {
		return "", pathError(".", errors.New("workspace must be a directory"))
	}
	pigoDir, err := openChecked(filepath.Join(root, ".pigo"), true)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", pathError(".pigo", err)
	}
	defer pigoDir.Close()

	skillsRoot := filepath.Join(".pigo", "skills")
	skillsPath := filepath.Join(root, skillsRoot)
	dir, err := openChecked(skillsPath, true)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", pathError(skillsRoot, err)
	}
	defer dir.Close()
	// Read one extra entry to detect overflow, without listing an unbounded dir.
	children, err := dir.ReadDir(maxEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", pathError(skillsRoot, err)
	}
	if len(children) > maxEntries {
		return "", pathError(skillsRoot, fmt.Errorf("directory exceeds %d entries", maxEntries))
	}
	sort.Slice(children, func(i, j int) bool { return children[i].Name() < children[j].Name() })
	var index []entry
	names := make(map[string]string)
	for _, child := range children {
		relDir := filepath.Join(skillsRoot, child.Name())
		absDir := filepath.Join(root, relDir)
		info, err := os.Lstat(absDir)
		if err != nil {
			return "", pathError(relDir, err)
		}
		if info.Mode().IsRegular() {
			continue
		}
		if !info.IsDir() {
			return "", pathError(relDir, errors.New("expected a real directory or ordinary file; links and special files are forbidden"))
		}
		candidate, err := openChecked(absDir, true)
		if err != nil {
			return "", pathError(relDir, err)
		}
		// Do not enumerate the candidate directory or recurse into it.
		relFile := filepath.Join(relDir, "SKILL.md")
		file, err := openChecked(filepath.Join(root, relFile), false)
		if err != nil {
			candidate.Close()
			if os.IsNotExist(err) {
				continue
			}
			return "", pathError(relFile, err)
		}
		item, parseErr := parseFrontmatter(file)
		closeErr := file.Close()
		dirCloseErr := candidate.Close()
		if err := errors.Join(parseErr, closeErr, dirCloseErr); err != nil {
			return "", pathError(relFile, err)
		}
		if previous, ok := names[item.Name]; ok {
			return "", pathError(relFile, fmt.Errorf("duplicate name %q (also in %s)", item.Name, previous))
		}
		if len(index) == maxSkills {
			return "", pathError(relFile, fmt.Errorf("index exceeds %d Skills", maxSkills))
		}
		item.Path = filepath.ToSlash(relFile)
		names[item.Name] = item.Path
		index = append(index, item)
	}
	if len(index) == 0 {
		return "", nil
	}
	sort.Slice(index, func(i, j int) bool { return index[i].Path < index[j].Path })
	data, err := json.Marshal(index)
	if err != nil {
		return "", pathError(skillsRoot, err)
	}
	if len(data) > maxIndex {
		return "", pathError(skillsRoot, fmt.Errorf("serialized index exceeds %d bytes", maxIndex))
	}
	return string(data), nil
}

func pathError(path string, err error) error {
	return fmt.Errorf("%s: %w", filepath.ToSlash(path), err)
}

// The project targets macOS and Linux. O_NONBLOCK prevents a concurrent FIFO
// replacement from hanging open; O_NOFOLLOW rejects a final-component link.
func openChecked(path string, directory bool) (*os.File, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !expectedType(before, directory) {
		return nil, errors.New("unexpected file type (symbolic links and special files are forbidden)")
	}
	return openAfterCheck(path, before, directory)
}

func openAfterCheck(path string, before os.FileInfo, directory bool) (*os.File, error) {
	flags := os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOFOLLOW
	if directory {
		flags |= syscall.O_DIRECTORY
	}
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, err
	}
	if err := checkOpened(path, before, f, directory); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func expectedType(info os.FileInfo, directory bool) bool {
	if directory {
		return info.IsDir()
	}
	return info.Mode().IsRegular()
}

func checkOpened(path string, before os.FileInfo, f *os.File, directory bool) error {
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	after, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !expectedType(opened, directory) || !expectedType(after, directory) ||
		!os.SameFile(before, opened) || !os.SameFile(opened, after) {
		return errors.New("file type or identity changed while opening")
	}
	return nil
}
