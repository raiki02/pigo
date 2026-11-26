package skill

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParseFrontmatter(t *testing.T) {
	tests := []struct {
		name, input, wantName, wantDescription string
	}{
		{"bare", "---\nname: test-123\ndescription: 中文说明\n---\nBODY", "test-123", "中文说明"},
		{"bom-crlf", "\ufeff---\r\nname: test\r\ndescription: 中文\r\n---\r\nBODY", "test", "中文"},
		{"json", "---\nname: \"test\"\ndescription: \"say \\\"hi\\\" \\\\ 中文\"\n---", "test", "say \"hi\" \\ 中文"},
		{"single", "---\nname: 'test'\ndescription: 'it''s \"fine\"'\n---\n", "test", "it's \"fine\""},
		{"comments-extra", "---\n# comment\n\nname: test # comment\ndescription: hash#tag # comment\nextra: 'ignored' # comment\n---\n", "test", "hash#tag"},
		{"quoted-complex", "---\nname: test\ndescription: \"[x]: &anchor # text\"\nextra: '{object}'\n---\n", "test", "[x]: &anchor # text"},
		{"limits", "---\nname: " + strings.Repeat("a", maxName) + "\ndescription: " + strings.Repeat("a", maxDescription) + "\n---\n", strings.Repeat("a", maxName), strings.Repeat("a", maxDescription)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseFrontmatter(strings.NewReader(tt.input))
			if err != nil || got.Name != tt.wantName || got.Description != tt.wantDescription || got.Path != "" {
				t.Fatalf("got %+v, error %v", got, err)
			}
		})
	}
}

func TestParseFrontmatterInvalid(t *testing.T) {
	valid := "---\nname: test\ndescription: okay\n---\n"
	tests := map[string]string{
		"empty": "", "no-opening": "name: test\n", "leading-blank": "\n" + valid,
		"opening-spaces":        " ---\nname: test\ndescription: okay\n---\n",
		"missing-name":          "---\ndescription: okay\n---\n",
		"missing-description":   "---\nname: test\n---\n",
		"duplicate-name":        strings.Replace(valid, "description:", "name: other\ndescription:", 1),
		"duplicate-description": strings.Replace(valid, "---\n", "---\ndescription: other\n", 1),
		"unclosed":              "---\nname: test\ndescription: okay\n",
		"closing-spaces":        strings.TrimSuffix(valid, "---\n") + " ---\n",
		"invalid-utf8":          strings.Replace(valid, "okay", "\xff", 1),
		"invalid-key":           strings.Replace(valid, "name:", "?name:", 1),
		"nested":                strings.Replace(valid, "name:", " name:", 1),
		"tab-nested":            strings.Replace(valid, "name:", "\tname:", 1),
	}
	for _, name := range []string{"Test", "-test", "test-", "a--b", "a_b", "a b", "中文", strings.Repeat("a", 65)} {
		tests["name-"+name] = strings.Replace(valid, "test", name, 1)
	}
	for _, value := range []string{"", "''", "\"\"", "'   '", "|", ">-", "[a]", "{a: b}", "&anchor foo", "*anchor", "!tag foo", "- item", "key: value", "key:", "\"bad\\x\"", "\"unclosed", "'unclosed", "'a'junk", "\"a\"#comment", "\"a\\n\"", "\"a\\t\"", "\"a\\u0000\"", "\"a\\u007f\"", "\"a\\u0085\"", "a\x00b", "a\tb", strings.Repeat("a", 1025), strings.Repeat("中", 342)} {
		tests["description-"+value] = strings.Replace(valid, "okay", value, 1)
	}
	for _, extra := range []string{"extra: |\n  text", "extra: [a]", "extra: {a: b}", "extra: &anchor text", "extra:\n  nested: x", "extra: 'unclosed", "- item", "extra: a\x00b"} {
		tests["extra-"+extra] = strings.Replace(valid, "name:", extra+"\nname:", 1)
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if got, err := parseFrontmatter(strings.NewReader(input)); err == nil || got != (entry{}) {
				t.Fatalf("got %+v, error %v", got, err)
			}
		})
	}
}

func TestFrontmatterBudgetAndNoBodyRead(t *testing.T) {
	header := "---\nname: test\ndescription: okay\n"
	exact := header + "#" + strings.Repeat("x", maxFrontmatter-len(header)-6) + "\n---\n"
	if len(exact) != maxFrontmatter {
		t.Fatal(len(exact))
	}
	crlfHeader := strings.ReplaceAll(header, "\n", "\r\n")
	crlfExact := crlfHeader + "#" + strings.Repeat("x", maxFrontmatter-len(crlfHeader)-8) + "\r\n---\r\n"
	if len(crlfExact) != maxFrontmatter {
		t.Fatal(len(crlfExact))
	}
	for _, input := range []string{header + "---\n", exact, crlfExact} {
		r := strings.NewReader(input + strings.Repeat("BODY", 10000))
		if _, err := parseFrontmatter(r); err != nil {
			t.Fatal(err)
		}
		if r.Len() != 40000 {
			t.Fatalf("body was read: %d bytes remain", r.Len())
		}
	}
	for _, input := range []string{
		strings.Replace(exact, "#", "#x", 1),
		header + strings.Repeat("x", maxFrontmatter),
	} {
		r := strings.NewReader(input)
		if _, err := parseFrontmatter(r); err == nil {
			t.Fatal("expected budget error")
		}
		if len(input)-r.Len() > maxFrontmatter+1 {
			t.Fatal("read beyond budget and single EOF probe")
		}
	}
}

func TestFrontmatterExactEOFBoundary(t *testing.T) {
	header := "---\nname: test\ndescription: okay\n"
	exact := header + "#" + strings.Repeat("x", maxFrontmatter-len(header)-5) + "\n---"
	if len(exact) != maxFrontmatter {
		t.Fatal(len(exact))
	}
	tests := []struct {
		name, input string
		wantError   bool
	}{
		{"exact-no-newline", exact, false},
		{"one-extra-byte", strings.Replace(exact, "#", "#x", 1), true},
		{"delimiter-extra-character", exact + "x", true},
		{"delimiter-extra-newline", exact + "\nBODY", true},
		{"crlf-over-budget", exact + "\r\nBODY", true},
		{"crlf-split-at-budget", strings.Replace(exact, "#x", "#", 1) + "\r\nBODY", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := strings.NewReader(tt.input)
			got, err := parseFrontmatter(r)
			if tt.wantError {
				if err == nil || !strings.Contains(err.Error(), "exceeds") || got != (entry{}) {
					t.Fatalf("got %+v, error %v", got, err)
				}
			} else if err != nil || got.Name != "test" || got.Description != "okay" {
				t.Fatalf("got %+v, error %v", got, err)
			}
			if len(tt.input)-r.Len() > maxFrontmatter+1 {
				t.Fatal("read beyond the single EOF probe")
			}
			if strings.HasSuffix(tt.input, "BODY") && r.Len() < len("BODY") {
				t.Fatal("body was read")
			}
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "skills", "test", "SKILL.md"), tt.input)
			index, err := LoadIndex(root)
			if tt.wantError {
				if err == nil || index != "" || !strings.Contains(err.Error(), "exceeds") {
					t.Fatalf("index %q, error %v", index, err)
				}
			} else if err != nil || index == "" {
				t.Fatalf("index %q, error %v", index, err)
			}
		})
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestFrontmatterReadErrors(t *testing.T) {
	want := errors.New("read denied")
	header := "---\nname: test\ndescription: okay\n"
	exact := header + "#" + strings.Repeat("x", maxFrontmatter-len(header)-5) + "\n---"
	for _, r := range []io.Reader{
		failingReader{want},
		io.MultiReader(strings.NewReader("---\nname: test\n"), failingReader{want}),
		io.MultiReader(strings.NewReader(exact), failingReader{want}),
	} {
		if _, err := parseFrontmatter(r); !errors.Is(err, want) {
			t.Fatalf("error not preserved: %v", err)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func addSkill(t *testing.T, root, folder, name, description string) string {
	t.Helper()
	path := filepath.Join(root, "skills", folder, "SKILL.md")
	writeFile(t, path, fmt.Sprintf("---\nname: %s\ndescription: %s\n---\nBODY MUST NOT BE INDEXED", name, description))
	return path
}

func wantIndexError(t *testing.T, root, path, message string) {
	t.Helper()
	got, err := LoadIndex(root)
	if got != "" || err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), message) {
		t.Fatalf("index %q, error %v; want path %q and message %q", got, err, path, message)
	}
}

func TestLoadIndexScopeAndEmpty(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "project")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	addSkill(t, parent, "parent", "parent", "ignored")
	addSkill(t, home, "home", "home", "ignored")
	t.Setenv("HOME", home)
	t.Setenv("SKILLS_DIR", filepath.Join(home, "skills"))
	writeFile(t, filepath.Join(root, "skill", "singular", "SKILL.md"), "invalid")
	for _, stage := range []string{"missing", "empty", "ignored"} {
		if stage == "empty" {
			if err := os.Mkdir(filepath.Join(root, "skills"), 0755); err != nil {
				t.Fatal(err)
			}
		}
		if stage == "ignored" {
			writeFile(t, filepath.Join(root, "skills", "SKILL.md"), "invalid")
			writeFile(t, filepath.Join(root, "skills", "ordinary.txt"), "invalid")
			writeFile(t, filepath.Join(root, "skills", "nested", "deeper", "SKILL.md"), "invalid")
		}
		got, err := LoadIndex(root)
		if err != nil || got != "" {
			t.Fatalf("%s: index %q, error %v", stage, got, err)
		}
	}
}

func TestLoadIndexSortedJSONAndNoBody(t *testing.T) {
	root := t.TempDir()
	addSkill(t, root, "z-folder", "different-name", "'it''s 中文 \"quoted\" <tag> \\ path'")
	addSkill(t, root, "a-folder", "second", "another")
	addSkill(t, root, "m-\"folder", "third", "third")
	got, err := LoadIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	var items []entry
	if err := json.Unmarshal([]byte(got), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Path != "skills/a-folder/SKILL.md" ||
		items[1].Path != "skills/m-\"folder/SKILL.md" ||
		items[2].Name != "different-name" || items[2].Description != "it's 中文 \"quoted\" <tag> \\ path" {
		t.Fatalf("%+v", items)
	}
	if strings.Contains(got, "BODY") || strings.Contains(got, "Available project skills") {
		t.Fatal("index contains body or Agent prompt")
	}
	for i := 0; i < 10; i++ {
		again, err := LoadIndex(root)
		if err != nil || got != again {
			t.Fatalf("unstable index %q, %v", again, err)
		}
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	if again, err := LoadIndex(alias); err != nil || again != got {
		t.Fatalf("root normalization: %q %v", again, err)
	}
}

func TestLoadIndexMetadataErrors(t *testing.T) {
	for name, content := range map[string]string{
		"invalid":     "---\nname: Bad\ndescription: valid\n---\n",
		"unclosed":    "---\nname: good\ndescription: valid\n",
		"over-budget": "---\n#" + strings.Repeat("x", maxFrontmatter),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			addSkill(t, root, "a-valid", "valid", "valid")
			writeFile(t, filepath.Join(root, "skills", "z-invalid", "SKILL.md"), content)
			wantIndexError(t, root, "skills/z-invalid/SKILL.md", "")
		})
	}
	root := t.TempDir()
	addSkill(t, root, "a", "duplicate", "a")
	addSkill(t, root, "b", "duplicate", "b")
	wantIndexError(t, root, "skills/b/SKILL.md", "duplicate name")
}

func TestLoadIndexLinks(t *testing.T) {
	for _, level := range []string{"root", "child", "file", "unrelated-child"} {
		for _, targetKind := range []string{"inside", "outside", "dangling"} {
			t.Run(level+"-"+targetKind, func(t *testing.T) {
				root := t.TempDir()
				targetRoot := root
				if targetKind != "inside" {
					targetRoot = t.TempDir()
				}
				target := filepath.Join(targetRoot, "target")
				if targetKind != "dangling" {
					if level == "file" {
						writeFile(t, target, "not parsed")
					} else if err := os.Mkdir(target, 0755); err != nil {
						t.Fatal(err)
					}
				}
				rel := "skills"
				switch level {
				case "child":
					rel = "skills/link"
				case "file":
					rel = "skills/link/SKILL.md"
				case "unrelated-child":
					rel = "skills/ordinary-link"
				}
				path := filepath.Join(root, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
				wantIndexError(t, root, rel, "")
			})
		}
	}
}

func TestLoadIndexWrongTypesAndFIFO(t *testing.T) {
	for _, rel := range []string{"skills", "skills/child", "skills/child/SKILL.md"} {
		t.Run("fifo-"+rel, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(path, 0600); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				got, err := LoadIndex(root)
				if got != "" || err == nil || !strings.Contains(err.Error(), rel) {
					t.Errorf("index %q error %v", got, err)
				}
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("FIFO caused blocking")
			}
		})
	}
	t.Run("skills-file", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "skills"), "ordinary")
		wantIndexError(t, root, "skills", "type")
	})
	t.Run("skill-directory", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "skills", "child", "SKILL.md"), 0755); err != nil {
			t.Fatal(err)
		}
		wantIndexError(t, root, "skills/child/SKILL.md", "type")
	})
}

func TestLoadIndexLimits(t *testing.T) {
	t.Run("entries", func(t *testing.T) {
		root := t.TempDir()
		for i := 0; i < maxEntries; i++ {
			writeFile(t, filepath.Join(root, "skills", fmt.Sprintf("file-%03d", i)), "")
		}
		if got, err := LoadIndex(root); err != nil || got != "" {
			t.Fatalf("exact limit: %q %v", got, err)
		}
		writeFile(t, filepath.Join(root, "skills", "overflow"), "")
		wantIndexError(t, root, "skills", "256 entries")
	})
	t.Run("skills", func(t *testing.T) {
		root := t.TempDir()
		for i := 0; i < maxSkills; i++ {
			name := fmt.Sprintf("skill-%02d", i)
			addSkill(t, root, name, name, "valid")
		}
		got, err := LoadIndex(root)
		var items []entry
		if err != nil || json.Unmarshal([]byte(got), &items) != nil || len(items) != maxSkills {
			t.Fatalf("exact Skill limit: %q %v", got, err)
		}
		addSkill(t, root, "z-overflow", "overflow", "valid")
		wantIndexError(t, root, "skills/z-overflow/SKILL.md", "64 Skills")
	})
	t.Run("index-bytes", func(t *testing.T) {
		root := t.TempDir()
		// Fixed JSON overhead is 2017 bytes for these 32 names and paths.
		for i := 0; i < 32; i++ {
			n := 961
			if i == 31 {
				n--
			}
			name := fmt.Sprintf("s-%02d", i)
			addSkill(t, root, name, name, strings.Repeat("a", n))
		}
		got, err := LoadIndex(root)
		if err != nil || len(got) != maxIndex {
			t.Fatalf("exact index limit: len %d, error %v", len(got), err)
		}
		addSkill(t, root, "s-31", "s-31", strings.Repeat("a", 961))
		wantIndexError(t, root, "skills", "32768 bytes")
	})
	t.Run("json-escaping", func(t *testing.T) {
		root := t.TempDir()
		for i := 0; i < 8; i++ {
			name := fmt.Sprintf("s-%02d", i)
			addSkill(t, root, name, name, strings.Repeat("<", maxDescription))
		}
		wantIndexError(t, root, "skills", "32768 bytes")
	})
}

func TestLoadIndexWorkspaceErrors(t *testing.T) {
	root := t.TempDir()
	wantIndexError(t, filepath.Join(root, "missing"), ".", "")
	path := filepath.Join(root, "file")
	writeFile(t, path, "")
	wantIndexError(t, path, ".", "directory")
}

func TestLoadIndexPermissions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses Unix permission checks")
	}
	for _, rel := range []string{"skills", "skills/child", "skills/child/SKILL.md"} {
		t.Run(rel, func(t *testing.T) {
			root := t.TempDir()
			addSkill(t, root, "child", "test", "valid")
			path := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0700) })
			got, err := LoadIndex(root)
			if got != "" || !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), rel) {
				t.Fatalf("index %q, permission error %v", got, err)
			}
		})
	}
}

func TestCheckOpenedRejectsReplacement(t *testing.T) {
	for _, replacement := range []string{"regular", "symlink", "fifo", "directory", "missing"} {
		t.Run(replacement, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "metadata")
			writeFile(t, path, "original")
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			switch replacement {
			case "regular":
				writeFile(t, path, "replacement")
			case "symlink":
				err = os.Symlink("missing-target", path)
			case "fifo":
				err = syscall.Mkfifo(path, 0600)
			case "directory":
				err = os.Mkdir(path, 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := checkOpened(path, before, f, false); err == nil {
				t.Fatal("replacement was accepted")
			}
		})
	}
	t.Run("opened-wrong-type", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "metadata")
		writeFile(t, path, "original")
		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := checkOpened(path, before, f, false); err == nil {
			t.Fatal("opened directory accepted as regular file")
		}
	})
}

func TestOpenRejectsChangesBetweenCheckAndOpen(t *testing.T) {
	for _, kind := range []string{"fifo", "symlink", "regular", "directory", "missing"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "metadata")
			writeFile(t, path, "original")
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			// Preserve the old inode so a new file cannot reuse its identity.
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "fifo":
				err = syscall.Mkfifo(path, 0600)
			case "symlink":
				err = os.Symlink(path+".old", path)
			case "regular":
				writeFile(t, path, "replacement")
			case "directory":
				err = os.Mkdir(path, 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				f, err := openAfterCheck(path, before, false)
				if f != nil {
					f.Close()
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("changed file was accepted")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("open blocked after FIFO replacement")
			}
		})
	}
}

func TestSpecialFilesAndClosedHandle(t *testing.T) {
	if f, err := openChecked("/dev/null", false); err == nil {
		f.Close()
		t.Fatal("device accepted")
	}
	// Keep the Unix socket path short on macOS.
	root, err := os.MkdirTemp("/tmp", "pigo-skill-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(root, "skills", "socket")
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	wantIndexError(t, root, "skills/socket", "")
	filePath := filepath.Join(root, "metadata")
	writeFile(t, filePath, "original")
	before, err := os.Lstat(filePath)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filePath)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := checkOpened(filePath, before, f, false); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closed handle error: %v", err)
	}
}
