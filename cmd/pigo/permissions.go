package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"pigo/internal/tools"
)

const permissionHelp = `-permission-mode default|acceptEdits|dontAsk|bypassPermissions (independent of -mode)
-permissions FILE reads trusted JSON arrays deny/ask/allow; no automatic project grants.
Default: ordinary local reads/search (read/ls/glob/grep) and delegation are allowed; edits, bash and MCP calls ask.
acceptEdits accepts ordinary local edits. dontAsk and -prompt reject unresolved prompts.
-yes = bypassPermissions; never overrides deny, forced prompts, role or workflow gates.
/permissions shows mode and grant counts; /permissions reset clears temporary file grants.`

type fileGrant struct{ tool, target string }
type fileGrants map[fileGrant]bool

// Caller holds the display lock for both confirmation and grant access.
func (g fileGrants) confirm(ctx context.Context, input *inputReader, out io.Writer, registry *tools.Registry, req tools.PermissionRequest) bool {
	if ctx.Err() != nil || input == nil {
		return false
	}
	call := req.Call.Function
	key := fileGrant{call.Name, req.Target}
	if req.CanRemember && g[key] {
		return true
	}
	fmt.Fprintf(out, "\nPermission (%s): ", req.Reason)
	if info, remote := registry.RemoteTool(call.Name); remote {
		fmt.Fprintf(out, "MCP service=%s origin=%s tool=%s arguments=%s", boundedTerminalString(info.Source), boundedTerminalString(info.Origin), boundedTerminalString(info.RemoteName), mcpArgumentsDisplay(call.Arguments))
	} else {
		fmt.Fprint(out, call.Name)
		if req.Target != "" {
			fmt.Fprintf(out, " target=%s", boundedTerminalString(req.Target))
		}
		preview, truncated := terminalPreview(call.Arguments)
		fmt.Fprintf(out, " arguments=%s", preview)
		if call.Name == "bash" && truncated {
			fmt.Fprintln(out, "\nDenied: command exceeds the confirmation preview.")
			return false
		}
	}
	if req.CanRemember {
		fmt.Fprint(out, "\nAllow? [y=once/session=same tool and file in this main session/N] ")
	} else {
		fmt.Fprint(out, "\nAllow? [y/N] ")
	}
	answer, err := input.next(ctx)
	if err != nil || ctx.Err() != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	case "session":
		if req.CanRemember {
			g[key] = true
			return true
		}
	}
	return false
}
