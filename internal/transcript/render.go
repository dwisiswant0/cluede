package transcript

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"path"
	"slices"
	"strings"
)

// OmittedText replaces the result of one of cluede's own tools.
const OmittedText = "[cluede output omitted]"

// IsOwnTool reports whether name is one of cluede's own MCP tools. Claude Code
// names an MCP tool mcp__<server>__<tool>, and the server segment depends on
// how cluede was installed (cluede, or plugin_cluede_cluede for the plugin),
// so the match is on a server segment that contains "cluede".
func IsOwnTool(name string) bool {
	rest, found := strings.CutPrefix(name, "mcp__")
	if !found {
		return false
	}

	server, tool, found := strings.Cut(rest, "__")
	if !found || !strings.Contains(server, "cluede") {
		return false
	}

	switch tool {
	case "sessions_list", "sessions_search", "sessions_read", "sessions_query":
		return true
	}

	return false
}

const (
	toolBash      = "Bash"
	fieldFilePath = "file_path"
)

// toolFields is the one table of which input fields to render for a tool, in
// order. Tools that aren't listed render as compact JSON. A tool with a
// file_path field also counts as touching that file.
func toolFields(tool string) []string {
	switch tool {
	case toolBash:
		return []string{"command", "description"}
	case "Edit":
		return []string{fieldFilePath, "old_string", "new_string"}
	case "Write":
		return []string{fieldFilePath, "content"}
	case "Read":
		return []string{fieldFilePath}
	}

	return nil
}

// toolInput is what a tool_use input yields: the searchable text and the raw
// path and command the call names.
type toolInput struct {
	text    string
	path    string
	command string
}

// parseToolInput renders a tool_use input. path is the input's file_path,
// else notebook_path, else path (Grep and Glob), whatever the tool; command is
// Bash's.
func parseToolInput(tool string, input jsontext.Value) toolInput {
	var obj map[string]jsontext.Value

	if json.Unmarshal(input, &obj, jsonOpts) != nil {
		return toolInput{text: compactJSON(input), path: "", command: ""}
	}

	parsed := toolInput{
		text:    "",
		path:    firstPath(obj),
		command: "",
	}

	if tool == toolBash {
		parsed.command = jsonString(obj["command"])
	}

	if fields := toolFields(tool); fields != nil {
		parsed.text = renderFields(obj, fields)
	} else {
		parsed.text = compactJSON(input)
	}

	return parsed
}

func firstPath(obj map[string]jsontext.Value) string {
	for _, name := range [...]string{fieldFilePath, "notebook_path", "path"} {
		if path := jsonString(obj[name]); path != "" {
			return path
		}
	}

	return ""
}

func renderFields(obj map[string]jsontext.Value, fields []string) string {
	var lines []string

	for _, name := range fields {
		val, found := obj[name]
		if !found {
			continue
		}

		text := jsonString(val)
		if val.Kind() != '"' {
			text = compactJSON(val)
		}

		if text != "" {
			lines = append(lines, name+": "+text)
		}
	}

	return strings.Join(lines, "\n")
}

func compactJSON(val jsontext.Value) string {
	if len(val) == 0 {
		return "{}"
	}

	dup := slices.Clone(val)
	if dup.Compact() == nil {
		return string(dup)
	}

	return string(val)
}

// toolResultText flattens a tool_result's content: a string, or a list whose
// text items are kept and image items become "[image]". Other items, such as
// tool_reference, carry nothing worth searching.
func toolResultText(content jsontext.Value) string {
	if content.Kind() == '"' {
		return jsonString(content)
	}

	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}

	if content.Kind() != '[' || json.Unmarshal(content, &items, jsonOpts) != nil {
		return ""
	}

	var parts []string

	for _, item := range items {
		switch item.Type {
		case blockText:
			parts = append(parts, item.Text)
		case blockImage:
			parts = append(parts, "[image]")
		}
	}

	return strings.Join(parts, "\n")
}

const (
	persistedOpen   = "<persisted-output>\nOutput too large ("
	persistedClose  = "</persisted-output>"
	persistedMarker = "). Full output saved to: "
)

// resolvePersisted swaps a <persisted-output> wrapper for the file it points
// at. Claude Code keeps only a 2 KB preview of a large result in the
// transcript and deletes the full file with the session, so the preview alone
// would lose the rest. Text after the wrapper (Bash appends a cwd note) stays.
// When the file can't be read, the wrapper and its preview stay as they are.
//
// The wrapper text comes from tool output, which an attacker can influence, so
// the path must look like a tool-results file before the reader sees it.
func (p *Parser) resolvePersisted(text string) string {
	if p.opts.ReadPersisted == nil {
		return text
	}

	start := strings.Index(text, persistedOpen)
	if start < 0 {
		return text
	}

	end := strings.Index(text[start:], persistedClose)
	if end < 0 {
		return text
	}

	end += start + len(persistedClose)

	_, rest, _ := strings.Cut(text[start+len(persistedOpen):end], persistedMarker)
	file, _, _ := strings.Cut(rest, "\n")

	if !isToolResultsFile(file) {
		return text
	}

	content, found := p.opts.ReadPersisted(file)
	if !found {
		return text
	}

	return text[:start] + content + text[end:]
}

func isToolResultsFile(file string) bool {
	return file != "" && path.IsAbs(file) && path.Clean(file) == file &&
		path.Ext(file) == ".txt" && path.Base(path.Dir(file)) == "tool-results"
}
