package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	maxSearchLimit        = 500
	defaultSearchLimit    = 200
	maxGrepLimit          = 200
	defaultGrepLimit      = 50
	maxGrepContext        = 3
	maxSearchPatternBytes = 4096
	maxGrepLineBytes      = 1024
)

func normalizeGlobPattern(p string) string {
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	return p
}

func validateGlobPattern(pattern string) error {
	if pattern == "" || len(pattern) > maxSearchPatternBytes || !utf8.ValidString(pattern) || strings.ContainsRune(pattern, 0) {
		return errors.New("invalid glob pattern")
	}
	if strings.HasPrefix(pattern, "/") || filepath.IsAbs(pattern) {
		return errors.New("glob pattern must be relative")
	}
	for _, seg := range strings.Split(pattern, "/") {
		if seg == "" || seg == ".." {
			return errors.New("invalid glob pattern")
		}
		if seg == "**" {
			continue
		}
		if _, err := pathpkg.Match(seg, "x"); err != nil {
			return errors.New("invalid glob pattern")
		}
	}
	return nil
}

func validateSearchArgs(name string, a args) error {
	if a.Pattern == nil || strings.TrimSpace(*a.Pattern) == "" {
		return errors.New("pattern is empty")
	}
	p := *a.Pattern
	if len(p) > maxSearchPatternBytes || !utf8.ValidString(p) || strings.ContainsRune(p, 0) {
		return errors.New("pattern is invalid or exceeds 4096 bytes")
	}
	if name == "glob" {
		p = normalizeGlobPattern(p)
		if err := validateGlobPattern(p); err != nil {
			return err
		}
		*a.Pattern = p
		return nil
	}
	if _, err := regexp.Compile(p); err != nil {
		return errors.New("invalid regexp pattern")
	}
	if a.Glob != nil {
		g := normalizeGlobPattern(*a.Glob)
		if strings.TrimSpace(g) == "" || len(g) > maxSearchPatternBytes || !utf8.ValidString(g) || strings.ContainsRune(g, 0) {
			return errors.New("glob is invalid or exceeds 4096 bytes")
		}
		if err := validateGlobPattern(g); err != nil {
			return err
		}
		*a.Glob = g
	}
	return nil
}

func matchGlob(pattern, name string) bool {
	p := strings.Split(pattern, "/")
	n := strings.Split(name, "/")
	dp := make([][]bool, len(p)+1)
	for i := range dp {
		dp[i] = make([]bool, len(n)+1)
	}
	dp[0][0] = true
	for i := 0; i <= len(p); i++ {
		for j := 0; j <= len(n); j++ {
			if !dp[i][j] || i == len(p) {
				continue
			}
			seg := p[i]
			if seg == "**" {
				dp[i+1][j] = true
				if j < len(n) {
					dp[i][j+1] = true
				}
				continue
			}
			if j < len(n) {
				if ok, err := pathpkg.Match(seg, n[j]); err == nil && ok {
					dp[i+1][j+1] = true
				}
			}
		}
	}
	return dp[len(p)][len(n)]
}

func relSlash(base, abs string) string {
	rel, err := filepath.Rel(base, abs)
	if err != nil {
		return filepath.ToSlash(abs)
	}
	return filepath.ToSlash(rel)
}

func skipSearchPath(rel string) bool {
	if sensitiveFile(rel) {
		return true
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".git" || part == ".pigo" {
			return true
		}
	}
	return false
}

func (r *Registry) isProtectedPath(abs string, info os.FileInfo) bool {
	if info == nil {
		return true
	}
	clean := filepath.Clean(abs)
	p := r.permissions
	if p.File != "" && filepath.Clean(p.File) == clean {
		return true
	}
	if p.MCPFile != "" && filepath.Clean(p.MCPFile) == clean {
		return true
	}
	if p.FileInfo != nil && os.SameFile(p.FileInfo, info) {
		return true
	}
	if p.MCPInfo != nil && os.SameFile(p.MCPInfo, info) {
		return true
	}
	for _, pf := range r.protected {
		if os.SameFile(pf.info, info) {
			return true
		}
	}
	return false
}

func truncateUTF8(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit], true
}

func fitSearchOutput[T any](items []T, truncated bool, build func([]T, bool) any) (any, error) {
	for {
		out := build(items, truncated)
		b, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		if len(b) <= MaxOutput {
			return out, nil
		}
		truncated = true
		if len(items) == 0 {
			return nil, errors.New("result exceeds output limit")
		}
		n := len(items) / 2
		if n >= len(items) {
			n = len(items) - 1
		}
		items = items[:n]
	}
}

type lsEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	Size *int64 `json:"size,omitempty"`
}

func (r *Registry) ls(ctx context.Context, a args, target permissionTarget) (any, error) {
	abs := filepath.Join(r.Workdir, target.resolved)
	st, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, errors.New("not a directory")
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	limit := defaultSearchLimit
	if a.Limit != nil {
		limit = *a.Limit
	}
	entries := make([]lsEntry, 0)
	for _, de := range des {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		childAbs := filepath.Join(abs, de.Name())
		rel := relSlash(r.Workdir, childAbs)
		if skipSearchPath(rel) {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			real, err := filepath.EvalSymlinks(childAbs)
			if err != nil || !inside(r.Workdir, real) {
				continue
			}
			if skipSearchPath(relSlash(r.Workdir, real)) {
				continue
			}
			info, err = os.Stat(real)
			if err != nil {
				continue
			}
		}
		if r.isProtectedPath(childAbs, info) {
			continue
		}
		typ := "other"
		var size *int64
		switch {
		case info.IsDir():
			typ = "dir"
		case info.Mode().IsRegular():
			typ = "file"
			s := info.Size()
			size = &s
		}
		entries = append(entries, lsEntry{Path: rel, Type: typ, Size: size})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		di, dj := entries[i].Type == "dir", entries[j].Type == "dir"
		if di != dj {
			return di
		}
		return entries[i].Path < entries[j].Path
	})
	truncated := false
	if len(entries) > limit {
		entries = entries[:limit]
		truncated = true
	}
	baseRel := filepath.ToSlash(target.resolved)
	return fitSearchOutput(entries, truncated, func(items []lsEntry, tr bool) any {
		return map[string]any{"path": baseRel, "entries": items, "truncated": tr}
	})
}

func (r *Registry) glob(ctx context.Context, a args, target permissionTarget) (any, error) {
	pattern := *a.Pattern
	baseAbs := filepath.Join(r.Workdir, target.resolved)
	st, err := os.Stat(baseAbs)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, errors.New("not a directory")
	}
	limit := defaultSearchLimit
	if a.Limit != nil {
		limit = *a.Limit
	}
	matches := make([]string, 0)
	truncated := false
	err = filepath.WalkDir(baseAbs, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == baseAbs {
			return nil
		}
		rel := relSlash(r.Workdir, p)
		if skipSearchPath(rel) || d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		relBase, err := filepath.Rel(baseAbs, p)
		if err != nil {
			return nil
		}
		if !matchGlob(pattern, filepath.ToSlash(relBase)) {
			return nil
		}
		info, err := d.Info()
		if err != nil || r.isProtectedPath(p, info) {
			return nil
		}
		if len(matches) >= limit {
			truncated = true
			return fs.SkipAll
		}
		matches = append(matches, rel)
		return nil
	})
	if err != nil && !errors.Is(err, fs.SkipAll) {
		return nil, err
	}
	sort.Strings(matches)
	baseRel := filepath.ToSlash(target.resolved)
	return fitSearchOutput(matches, truncated, func(items []string, tr bool) any {
		return map[string]any{"path": baseRel, "pattern": pattern, "matches": items, "truncated": tr}
	})
}

type grepMatch struct {
	Path   string   `json:"path"`
	Line   int      `json:"line"`
	Text   string   `json:"text"`
	Before []string `json:"before,omitempty"`
	After  []string `json:"after,omitempty"`
}

func (r *Registry) grep(ctx context.Context, a args, target permissionTarget) (any, error) {
	re, err := regexp.Compile(*a.Pattern)
	if err != nil {
		return nil, errors.New("invalid regexp pattern")
	}
	baseAbs := filepath.Join(r.Workdir, target.resolved)
	st, err := os.Stat(baseAbs)
	if err != nil {
		return nil, err
	}
	contextLines := 0
	if a.Context != nil {
		contextLines = *a.Context
	}
	limit := defaultGrepLimit
	if a.Limit != nil {
		limit = *a.Limit
	}
	globPat := ""
	if a.Glob != nil {
		globPat = *a.Glob
	}
	matches := make([]grepMatch, 0)
	truncated := false
	searching := true

	scanText := func(rel string, content []byte) {
		if !searching {
			return
		}
		lines := strings.Split(string(content), "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		for i, line := range lines {
			if !searching {
				return
			}
			if i%1024 == 0 && ctx.Err() != nil {
				searching = false
				return
			}
			line = strings.TrimSuffix(line, "\r")
			if !re.MatchString(line) {
				continue
			}
			if len(matches) >= limit {
				truncated = true
				searching = false
				return
			}
			text, cut := truncateUTF8(line, maxGrepLineBytes)
			if cut {
				truncated = true
			}
			m := grepMatch{Path: rel, Line: i + 1, Text: text}
			if contextLines > 0 {
				start := i - contextLines
				if start < 0 {
					start = 0
				}
				for j := start; j < i; j++ {
					b, c := truncateUTF8(strings.TrimSuffix(lines[j], "\r"), maxGrepLineBytes)
					if c {
						truncated = true
					}
					m.Before = append(m.Before, b)
				}
				end := i + contextLines + 1
				if end > len(lines) {
					end = len(lines)
				}
				for j := i + 1; j < end; j++ {
					b, c := truncateUTF8(strings.TrimSuffix(lines[j], "\r"), maxGrepLineBytes)
					if c {
						truncated = true
					}
					m.After = append(m.After, b)
				}
			}
			matches = append(matches, m)
		}
	}

	switch {
	case st.Mode().IsRegular():
		rel := filepath.ToSlash(target.resolved)
		if globPat == "" || matchGlob(globPat, pathpkg.Base(rel)) {
			b, err := readRegular(baseAbs, MaxFile)
			if err != nil {
				return nil, err
			}
			scanText(rel, b)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
	case st.IsDir():
		walkErr := filepath.WalkDir(baseAbs, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if !searching {
				return fs.SkipAll
			}
			if p == baseAbs {
				return nil
			}
			rel := relSlash(r.Workdir, p)
			if skipSearchPath(rel) || d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			if globPat != "" {
				relBase, err := filepath.Rel(baseAbs, p)
				if err != nil || !matchGlob(globPat, filepath.ToSlash(relBase)) {
					return nil
				}
			}
			info, err := d.Info()
			if err != nil || r.isProtectedPath(p, info) {
				return nil
			}
			b, err := readRegular(p, MaxFile)
			if err != nil {
				return nil
			}
			scanText(rel, b)
			if !searching {
				return fs.SkipAll
			}
			return nil
		})
		if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
			return nil, walkErr
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	default:
		return nil, errors.New("not a regular file or directory")
	}

	baseRel := filepath.ToSlash(target.resolved)
	return fitSearchOutput(matches, truncated, func(items []grepMatch, tr bool) any {
		return map[string]any{
			"path":        baseRel,
			"pattern":     *a.Pattern,
			"matches":     items,
			"match_count": len(items),
			"truncated":   tr,
		}
	})
}
