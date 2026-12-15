package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPermissionFlags(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "permissions.json")
	if err := os.WriteFile(file, []byte(`{"allow":["write(src/**)","bash(go test ./...)","mcp(docs/search)"],"deny":["read(.env)"],"ask":["dispatch_subagents"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	parse := func(args ...string) (Config, error) {
		return Parse(append([]string{"-workdir", dir}, args...), func(k string) string {
			if k == "DEEPSEEK_API_KEY" {
				return "fake"
			}
			return ""
		})
	}
	c, err := parse()
	if err != nil || c.Permissions.Mode != "default" || len(c.Permissions.Rules) != 0 {
		t.Fatal("implicit grant", err)
	}
	c, err = parse("-permissions", file, "-yes", "-mode", "plan")
	if err != nil || c.Mode != "plan" || c.Permissions.Mode != "bypassPermissions" || len(c.Permissions.Rules) != 5 || c.Permissions.Rules[0].Action != "deny" {
		t.Fatal("bad policy", err)
	}
	for _, args := range [][]string{{"-permission-mode", "auto"}, {"-permission-mode", "dontAsk", "-yes"}, {"-permissions", ""}, {"-permissions", dir}} {
		if _, err := parse(args...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestInvalidPermissionsFailClosed(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rules")
	for _, raw := range []string{`null`, `{"allow":[] , "allow":[]}`, `{"deny":null}`, `{"ask":[null]}`, `{"unknown":[]}`, `{"deny":["read(../outside)"]}`, `{"deny":["read(**/a)"]}`, `{"allow":["mcp(unknown)"]}`, `{"allow":["write", "other"]}`, `{"allow":["bash()"]}`} {
		if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		var p Permissions
		if err := p.load(file); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}
