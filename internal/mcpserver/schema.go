package mcpserver

// The input schemas are written out, not inferred from the input structs:
// the struct tags would carry the descriptions, and a description that fits a
// tag is too short to say a default and a limit.

// property is one entry of a JSON Schema's properties.
type property = map[string]any

func text(description string) property { return scalar("string", description) }

func integer(description string) property { return scalar("integer", description) }

func flag(description string) property { return scalar("boolean", description) }

func scalar(kind, description string) property {
	return property{keyType: kind, "description": description}
}

// enumList is an array of strings drawn from values.
func enumList(description string, values []string) property {
	return property{
		keyType: "array", "description": description, "items": property{keyType: "string", "enum": values},
	}
}

// object is the schema of an arguments object. Unknown properties are
// rejected, so a misspelled parameter is an error and not a silent default.
func object(properties map[string]property, required ...string) map[string]any {
	schema := map[string]any{keyType: "object", "properties": properties, "additionalProperties": false}

	if len(required) > 0 {
		schema["required"] = required
	}

	return schema
}

// keyType is the JSON Schema keyword for a value's type.
const keyType = "type"

const (
	projectHelp = `"*" for every project, or a project path or a substring of one. Default: the current project.`
	sinceHelp   = "RFC 3339 time or YYYY-MM-DD date."
)

func listSchema() map[string]any {
	return object(map[string]property{
		"project":           text(projectHelp),
		"since":             text("Keep sessions that ended at or after this. " + sinceHelp),
		"until":             text("Keep sessions that started before this. " + sinceHelp),
		"parent":            text("List only the subagents of this session id."),
		"include_subagents": flag("Include subagent sessions. Default: false."),
		"limit":             integer("Sessions to return. Default 20, maximum 100."),
	})
}

func searchSchema() map[string]any {
	return object(map[string]property{
		"query":             text(`FTS5 query: terms, "exact phrase", prefix*, AND, OR, NOT.`),
		"project":           text(projectHelp),
		"session":           text("Search only this session id. Overrides project."),
		"since":             text("Keep events at or after this. " + sinceHelp),
		"until":             text("Keep events before this. " + sinceHelp),
		"kinds":             enumList("Keep only events of these kinds. Default: all kinds.", eventKinds()),
		"include_subagents": flag("Include events of subagent sessions. Default: true."),
		"limit":             integer("Hits to return. Default 20, maximum 50."),
	}, "query")
}

func readSchema() map[string]any {
	return object(map[string]property{
		"session": text("Session id, from sessions_list or sessions_search."),
		"uuid": text("Center the window on the event with this uuid, or with a unique " +
			"prefix of at least 8 characters, such as a citation's uuid8."),
		"around_seq": integer("Center the window on this seq."),
		"from_seq":   integer("First seq of a range."),
		"from_part":  integer("Part of from_seq to start at, as a next line gives it. Default 0."),
		"to_seq":     integer("Last seq of a range."),
		"before":     integer("Rows before the uuid or around_seq. Default 3."),
		"after":      integer("Rows after the uuid or around_seq. Default 12."),
		"max_chars":  integer("Text budget in characters. Default 20000, maximum 40000."),
	}, "session")
}

func querySchema() map[string]any {
	return object(map[string]property{"sql": text("One read-only SQLite statement.")}, "sql")
}
