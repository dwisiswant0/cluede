package transcript

import (
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"strings"
)

// PathKind says how a file under a project directory is indexed.
type PathKind int

const (
	// PathNone is a file that is archived but not indexed: workflow
	// journal.jsonl, history.jsonl, tool-results, meta files.
	PathNone PathKind = iota
	// PathMain is a session transcript, <sid>.jsonl.
	PathMain
	// PathSetAside is a transcript Claude Code set aside:
	// <sid>.jsonl.superseded-<ts> or <sid>.orphaned-<ts>-<x>.jsonl. It
	// belongs to session <sid>.
	PathSetAside
	// PathSubagent is <sid>/subagents/**/agent-<agentId>.jsonl.
	PathSubagent
)

// PathInfo is the result of [ClassifyPath].
type PathInfo struct {
	Kind PathKind
	// SessionID is the session the file's events belong to: the session id
	// for a main or set-aside file, the agent id for a subagent file.
	SessionID string
	// ParentID is the main session that spawned a subagent. Empty otherwise.
	ParentID string
}

// ClassifyPath classifies a file by its path relative to a project directory
// (~/.claude/projects/<project>). Session ids are UUIDs, which is what keeps
// stray files such as journal.jsonl out of the index.
//
// A subagent's description, agent type and tool_use_id are in
// agent-<agentId>.meta.json next to its transcript; see [ParseSubagentMeta].
func ClassifyPath(rel string) PathInfo {
	segs := strings.Split(filepath.ToSlash(rel), "/")
	if len(segs) == 1 {
		return classifyTopLevel(segs[0])
	}

	return classifySubagent(segs)
}

func classifyTopLevel(name string) PathInfo {
	if sid, found := strings.CutSuffix(name, ".jsonl"); found && isUUID(sid) {
		return PathInfo{Kind: PathMain, SessionID: sid, ParentID: ""}
	}

	if sid, found := setAsideSession(name); found {
		return PathInfo{Kind: PathSetAside, SessionID: sid, ParentID: ""}
	}

	return notIndexed()
}

// classifySubagent matches <sid>/subagents/**/agent-<agentId>.jsonl.
func classifySubagent(segs []string) PathInfo {
	if len(segs) < minSubagentSegments || !isUUID(segs[0]) || segs[1] != "subagents" {
		return notIndexed()
	}

	agent, found := strings.CutPrefix(segs[len(segs)-1], "agent-")
	if found {
		agent, found = strings.CutSuffix(agent, ".jsonl")
	}

	if !found || agent == "" {
		return notIndexed()
	}

	return PathInfo{Kind: PathSubagent, SessionID: agent, ParentID: segs[0]}
}

func setAsideSession(name string) (string, bool) {
	if len(name) <= uuidLen || !isUUID(name[:uuidLen]) {
		return "", false
	}

	rest := name[uuidLen:]
	setAside := strings.HasPrefix(rest, ".jsonl.superseded-") ||
		strings.HasPrefix(rest, ".orphaned-") && strings.HasSuffix(rest, ".jsonl")

	return name[:uuidLen], setAside
}

// notIndexed is the zero PathInfo, spelled out because the linter wants every
// field of a struct literal.
func notIndexed() PathInfo { return PathInfo{Kind: PathNone, SessionID: "", ParentID: ""} }

const (
	uuidPattern         = "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx"
	uuidLen             = len(uuidPattern)
	minSubagentSegments = 3 // <sid>/subagents/agent-<id>.jsonl
)

// isUUID reports whether str has the 8-4-4-4-12 hex shape.
func isUUID(str string) bool {
	if len(str) != len(uuidPattern) {
		return false
	}

	for idx := range len(str) {
		char := str[idx]
		isDash := uuidPattern[idx] == '-'

		if isDash != (char == '-') || !isDash && !isHex(char) {
			return false
		}
	}

	return true
}

func isHex(char byte) bool {
	return char >= '0' && char <= '9' || char >= 'a' && char <= 'f' || char >= 'A' && char <= 'F'
}

// SubagentMeta is the content of agent-<agentId>.meta.json.
type SubagentMeta struct {
	AgentType   string `json:"agentType"`
	Description string `json:"description"`
	ToolUseID   string `json:"toolUseId"`
}

// ParseSubagentMeta decodes a subagent's meta.json, ignoring unknown fields.
func ParseSubagentMeta(data []byte) (SubagentMeta, error) {
	var meta SubagentMeta

	err := json.Unmarshal(data, &meta, jsonOpts)
	if err != nil {
		return SubagentMeta{}, fmt.Errorf("transcript: decode subagent meta: %w", err)
	}

	return meta, nil
}
