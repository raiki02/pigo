package main

import (
	"testing"

	"pigo/internal/tools"
)

func TestMCPResultCategory(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{tools.Failure("circuit_open", "MCP route unavailable", "private"), "circuit_open"},
		{tools.Failure("batch_rejected", "private", "private"), "batch_rejected"},
		{tools.Failure("invalid_call", "private", "private"), "invalid_call"},
		{tools.Failure("denied", "blocked by permission rule", "private"), "permission_denied"},
		{`{"status":"denied","executed":false}`, "permission_denied"},
		{`{"status":"captured","executed":false}`, ""},
		{`{"isError":true,"error":"remote_tool_error","text":"private"}`, "remote_tool_error"},
		{`{"isError":true,"code":"private","error":"private"}`, "call_failed"},
	} {
		if got := mcpResultCategory(tc.raw); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}
