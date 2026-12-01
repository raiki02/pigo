package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// ToolCapability is the local, conservative classification of a remote tool.
type ToolCapability string

const (
	CapabilityRead    ToolCapability = "read"
	CapabilityEdit    ToolCapability = "edit"
	CapabilityExecute ToolCapability = "execute"
	CapabilityControl ToolCapability = "control"
	CapabilityUnknown ToolCapability = "unknown"
)

const ClassifierVersion = "capability-v1"

type ToolCapabilitySnapshot struct {
	ServerID          string
	RemoteName        string
	Capability        ToolCapability
	Confidence        int
	Reasons           []string
	Fingerprint       string
	ClassifierVersion string
	CaptureOnly       bool
}

func classifyTool(serverID, name, description string, schema json.RawMessage) ToolCapabilitySnapshot {
	text := strings.ToLower(name + "\n" + description + "\n" + string(schema))
	execute := score(text, "shell", "bash", "command", "exec", "execute", "run process", "deploy", "restart", "kill")
	edit := score(text, "write", "edit", "update", "delete", "remove", "create", "patch", "modify", "insert", "content", "old_text", "new_text")
	read := score(text, "read", "get", "list", "search", "query", "fetch", "find", "lookup", "retrieve")
	capability := CapabilityUnknown
	confidence := 0
	reasons := []string{"insufficient or conflicting capability signals"}
	if execute > 0 {
		capability, confidence, reasons = CapabilityExecute, min(100, 70+execute*5), []string{"execution signal in tool metadata"}
	} else if edit > read && edit > 0 {
		capability, confidence, reasons = CapabilityEdit, min(100, 60+edit*5), []string{"mutation signal in tool metadata"}
	} else if read > edit && read > 0 {
		capability, confidence, reasons = CapabilityRead, min(100, 60+read*5), []string{"query signal in tool metadata"}
	}
	return ToolCapabilitySnapshot{ServerID: serverID, RemoteName: name, Capability: capability,
		Confidence: confidence, Reasons: reasons, Fingerprint: fingerprint(serverID, name, description, schema),
		ClassifierVersion: ClassifierVersion, CaptureOnly: capability == CapabilityEdit}
}

func score(text string, words ...string) int {
	total := 0
	for _, word := range words {
		if strings.Contains(text, word) {
			total++
		}
	}
	return total
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func fingerprint(serverID, name, description string, schema json.RawMessage) string {
	b, _ := json.Marshal(struct {
		ServerID, Name, Description string
		Schema                      json.RawMessage
	}{serverID, name, description, schema})
	sum := sha256.Sum256(append([]byte(ClassifierVersion+"\n"), b...))
	return hex.EncodeToString(sum[:])
}
