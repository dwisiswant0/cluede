package store

import (
	"cmp"
	"context"
	"slices"
	"strings"
)

// List parameter limits.
const (
	DefaultListLimit = 20
	MaxListLimit     = 100
	// ListPromptChars cuts first_prompt in list results.
	ListPromptChars = 300
)

// ListParams are the sessions_list parameters.
type ListParams struct {
	// Project is "" for the current project, [AllProjects], or a path or
	// substring of one.
	Project string
	// Since keeps sessions that ended at or after it; Until keeps sessions
	// that started before it. Each is RFC 3339 or a YYYY-MM-DD date.
	Since, Until string
	// Parent keeps only the subagents of this session id.
	Parent string
	// IncludeSubagents adds subagent sessions; Parent implies it.
	IncludeSubagents bool
	Limit            int
}

// SessionRow is one sessions row as list returns it.
type SessionRow struct {
	ID, Kind, Project, ParentID, ToolUseID, Cwd, GitBranch string
	Title, FirstPrompt, AgentType, Description             string
	StartedAt, EndedAt                                     string
	NPrompts, NEvents                                      int
	// FilesTouched and PRURLs are the stored JSON arrays.
	FilesTouched, PRURLs string
}

// ListResult is the answer to [Reader.List].
type ListResult struct {
	// Scope is the project scope the query used.
	Scope    string
	Limit    int
	Sessions []SessionRow
	// More reports that more sessions matched than Limit.
	More bool
}

// List returns sessions, newest first, from the shared index and, when the
// reader holds one, the isolated index.
func (r *Reader) List(ctx context.Context, params ListParams) (*ListResult, error) {
	ctx, done, err := r.read.begin(ctx, opTimeout)
	if err != nil {
		return nil, err
	}

	defer done()

	res := new(ListResult)
	res.Limit = clampLimit(params.Limit, DefaultListLimit, MaxListLimit)

	var filter clauses

	res.Scope = r.projectClause(&filter, params.Project)

	switch {
	case params.Parent != "":
		filter.add("s.parent_id = ?", params.Parent)
	case !params.IncludeSubagents:
		filter.add("s.kind = 'main'")
	}

	err = filter.timeRange("s.ended_at", "s.started_at", params.Since, params.Until)
	if err != nil {
		return nil, err
	}

	for _, schema := range r.schemas {
		rows, err := r.listSchema(schema, &filter, res.Limit+1)
		if err != nil {
			return nil, interrupted(ctx, err)
		}

		res.Sessions = append(res.Sessions, rows...)
	}

	slices.SortFunc(res.Sessions, func(a, b SessionRow) int {
		return cmp.Or(-cmp.Compare(a.EndedAt, b.EndedAt), cmp.Compare(a.ID, b.ID))
	})

	res.More = len(res.Sessions) > res.Limit
	if res.More {
		res.Sessions = res.Sessions[:res.Limit]
	}

	return res, nil
}

func (r *Reader) listSchema(schema string, filter *clauses, limit int) ([]SessionRow, error) {
	sql := `SELECT s.id, s.kind, s.project, s.parent_id, s.tool_use_id, s.cwd, s.git_branch, s.title,
  substr(s.first_prompt, 1, ?), length(s.first_prompt), s.agent_type, s.description, s.started_at, s.ended_at,
  s.n_prompts, s.n_events, s.files_touched, s.pr_urls
FROM ` + qualify(schema, "sessions") + ` s WHERE 1` + filter.where() + ` ORDER BY s.ended_at DESC, s.id LIMIT ?`

	var rows []SessionRow

	err := eachRow(r.read.conn, sql, func(cur *cursor) bool {
		rows = append(rows, scanSession(cur))

		return true
	}, slices.Concat([]any{ListPromptChars}, filter.args, []any{limit})...)

	return rows, err
}

// scanSession reads a row of the listSchema select.
func scanSession(cur *cursor) SessionRow {
	var row SessionRow

	row.ID = cur.text()
	row.Kind = cur.text()
	row.Project = cur.text()
	row.ParentID = cur.text()
	row.ToolUseID = cur.text()
	row.Cwd = cur.text()
	row.GitBranch = cur.text()
	row.Title = cur.text()
	row.FirstPrompt = cur.text()

	if cur.integer() > ListPromptChars {
		row.FirstPrompt = strings.TrimRight(row.FirstPrompt, " \n") + "…"
	}

	row.AgentType = cur.text()
	row.Description = cur.text()
	row.StartedAt = cur.text()
	row.EndedAt = cur.text()
	row.NPrompts = cur.integer()
	row.NEvents = cur.integer()
	row.FilesTouched = cur.text()
	row.PRURLs = cur.text()

	return row
}

// qualify returns table name prefixed with schema. schema comes from the
// reader's own fixed list, never from a caller.
func qualify(schema, table string) string { return schema + "." + table }
