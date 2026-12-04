package store

import (
	"fmt"
	"math"
	"strings"
)

// The Render methods of the four result types, and the attr lists their
// items are rendered from. Each type has one Render for text and one
// RenderJSON; both call the same render, and the same attr lists decide which
// values are framed.

// countAttr is a count in a trailer: key in JSON, label in text.
func countAttr(label, key string, count int) attr {
	att := plainAttr(key, count)
	att.label = label

	return att
}

func inBlock(att attr) attr {
	att.place = block

	return att
}

func inBody(att attr) attr {
	att.place = body

	return att
}

// listTrailer closes a response whose items may have been cut short by the
// size caps.
func listTrailer(label string, shown, total int, more bool, what string) trailer {
	var end trailer

	more = more || shown < total

	end.counts = []attr{countAttr(label, "shown", shown), plainAttr("more", more)}

	if shown < total {
		end.note = fmt.Sprintf("response size cap reached; showing %d of %d %s", shown, total, what)
	}

	return end
}

// Render renders the list as a response.
func (r *ListResult) Render(format Format, meta Meta) string {
	return r.render(newDoc(textMode(format)), meta)
}

// RenderJSON renders the list as one JSON object whose stored text is framed.
func (r *ListResult) RenderJSON(meta Meta) string { return r.render(newDoc(modeJSON), meta) }

func (r *ListResult) render(resp *doc, meta Meta) string {
	var hdr head

	hdr.tool, hdr.scope, hdr.scoped, hdr.meta = "sessions_list", r.Scope, true, meta
	hdr.limits, hdr.array = []attr{plainAttr("limit", r.Limit)}, "sessions"

	resp.open(hdr)

	shown := 0

	for _, row := range r.Sessions {
		if !resp.item(resp.entry(sessionAttrs(row))) {
			break
		}

		shown++
	}

	resp.close(listTrailer("sessions", shown, len(r.Sessions), r.More, "sessions; narrow with since, until or project"))

	return resp.out.String()
}

func sessionAttrs(row SessionRow) []attr {
	return []attr{
		plainAttr("id", row.ID), plainAttr("kind", row.Kind), plainAttr("started_at", row.StartedAt),
		plainAttr("ended_at", row.EndedAt), plainAttr("n_prompts", row.NPrompts), plainAttr("n_events", row.NEvents),
		optionalAttr("parent_id", row.ParentID), optionalAttr("tool_use_id", row.ToolUseID),
		optionalData("project", row.Project, projectChars), optionalData("cwd", row.Cwd, projectChars),
		optionalData("git_branch", row.GitBranch, branchChars), optionalData("agent_type", row.AgentType, agentTypeChars),
		inBlock(optionalData("title", row.Title, titleChars)),
		inBlock(optionalData("first_prompt", row.FirstPrompt, ListPromptChars+1)),
		inBlock(optionalData("description", row.Description, descriptionChars)),
		inBlock(listAttr("files_touched", row.FilesTouched, filesChars)),
		inBlock(listAttr("pr_urls", row.PRURLs, prsChars)),
	}
}

// Render renders the search result as a response.
func (r *SearchResult) Render(format Format, meta Meta) string {
	return r.render(newDoc(textMode(format)), meta)
}

// RenderJSON renders the search result as one JSON object whose stored text
// is framed.
func (r *SearchResult) RenderJSON(meta Meta) string { return r.render(newDoc(modeJSON), meta) }

func (r *SearchResult) render(resp *doc, meta Meta) string {
	var hdr head

	hdr.tool, hdr.scope, hdr.scoped, hdr.meta = "sessions_search", r.Scope, true, meta
	hdr.limits = []attr{
		plainAttr("limit", r.Limit), plainAttr("snippet_tokens", SnippetTokens),
		plainAttr("query_bytes", MaxSearchQueryBytes), plainAttr("query_terms", MaxSearchQueryTerms),
	}
	hdr.array = "hits"

	query := plainAttr("query", truncate(r.Query, queryChars))
	query.quote = true
	hdr.extras = []attr{query}

	if r.QueryUsed != "" {
		used := plainAttr("query_used", truncate(r.QueryUsed, queryChars))
		used.quote = true
		hdr.extras = append(hdr.extras, used)
	}

	resp.open(hdr)

	shown := 0

	for _, hit := range r.Hits {
		if !resp.item(resp.entry(hitAttrs(hit))) {
			break
		}

		shown++
	}

	resp.close(listTrailer("hits", shown, len(r.Hits), r.More, "hits; narrow the query"))

	return resp.out.String()
}

func hitAttrs(hit Hit) []attr {
	return []attr{
		plainAttr("session", hit.Session), plainAttr("uuid", hit.UUID), plainAttr("seq", hit.Seq),
		plainAttr("part", hit.Part), plainAttr("ts", hit.TS), plainAttr("kind", hit.Kind),
		plainAttr("score", hit.Score), optionalData("tool", hit.Tool, toolChars),
		plainList("also_in", hit.AlsoIn, hit.AlsoInMore),
		inBlock(dataAttr("snippet", hit.Snippet, MaxSnippetChars)),
	}
}

// Render renders the rows as a response. If the response caps end the list
// before the rows do, Next names the first row left out. A first row that
// alone would break the caps is cut, as [Reader.Read] cuts a first row that
// breaks its budget, so that a caller following Next always advances.
func (r *ReadResult) Render(format Format, meta Meta) string {
	return r.render(newDoc(textMode(format)), meta)
}

// RenderJSON renders the rows as one JSON object whose stored text is framed.
func (r *ReadResult) RenderJSON(meta Meta) string { return r.render(newDoc(modeJSON), meta) }

func (r *ReadResult) render(resp *doc, meta Meta) string {
	var hdr head

	hdr.tool, hdr.scope, hdr.scoped, hdr.meta = "sessions_read", "session:"+r.Session, true, meta
	hdr.limits = []attr{
		plainAttr("before", r.Before), plainAttr("after", r.After), plainAttr("max_chars", r.MaxChars),
	}
	hdr.array = "rows"

	resp.open(hdr)

	shown, next := resp.addRows(r.Rows)
	if next == nil {
		next = r.Next
	}

	var end trailer

	end.counts, end.paged = []attr{countAttr("rows", "shown", shown)}, true

	if next != nil {
		end.next = []attr{
			plainAttr("session", r.Session), plainAttr("from_seq", next.Seq), plainAttr("from_part", next.Part),
		}
	}

	resp.close(end)

	return resp.out.String()
}

// addRows adds rows while they fit and returns how many it added and, when
// it stopped early, the first row left out.
func (dc *doc) addRows(rows []ReadRow) (int, *ReadPos) {
	shown := 0

	for _, row := range rows {
		if !dc.item(dc.entry(rowAttrs(row))) {
			if shown > 0 || !dc.item(dc.entry(rowAttrs(dc.cutToFit(row)))) {
				return shown, &ReadPos{Seq: row.Seq, Part: row.Part}
			}
		}

		shown++
	}

	return shown, nil
}

// cutToFit cuts the text of row until its item fits the empty remainder of
// the response. The text is measured as written, so a JSON escape that
// outgrows its characters shrinks the cut further.
func (dc *doc) cutToFit(row ReadRow) ReadRow {
	text := row.Text

	row.Text, row.Cut = "", true

	base := dc.used
	base.add(dc.entry(rowAttrs(row)))
	base.addRune('\n')

	row.Text = prefix(text, base, itemCaps())

	for row.Text != "" && !dc.fits(dc.entry(rowAttrs(row))) {
		row.Text = truncate(row.Text, units(row.Text)/2) //nolint:mnd // halve until it fits
	}

	return row
}

func rowAttrs(row ReadRow) []attr {
	return []attr{
		plainAttr("seq", row.Seq), plainAttr("part", row.Part), plainAttr("block", row.Block),
		plainAttr("uuid", row.UUID), plainAttr("ts", row.TS), plainAttr("kind", row.Kind),
		plainAttr("chars", row.Chars), optionalAttr("parent_uuid", row.ParentUUID),
		optionalAttr("tool_use_id", row.ToolUseID), optionalData("tool", row.Tool, toolChars),
		flagAttr("cut", row.Cut),
		inBody(dataAttr("text", row.Text, math.MaxInt)),
	}
}

// Render renders the query result as a response.
func (r *QueryResult) Render(format Format, meta Meta) string {
	return r.render(newDoc(textMode(format)), meta)
}

// RenderJSON renders the query result as one JSON object whose stored text is
// framed. Rows are arrays of values in the order of the columns.
func (r *QueryResult) RenderJSON(meta Meta) string { return r.render(newDoc(modeJSON), meta) }

func (r *QueryResult) render(resp *doc, meta Meta) string {
	var hdr head

	hdr.tool, hdr.scope, hdr.scoped, hdr.meta = "sessions_query", "sql", true, meta
	hdr.limits = []attr{
		plainAttr("rows", MaxQueryRows), plainAttr("chars", MaxQueryChars), plainAttr("cell_chars", MaxCellChars),
		plainAttr("timeout", QueryTimeout.String()),
	}
	hdr.array = "rows"

	columns := dataList("columns", r.Columns, 0, maxColumnNameChars)
	columns.sep, columns.omitEmpty = cellSeparator, false
	hdr.extras = []attr{columns}

	resp.open(hdr)

	shown := 0

	for _, row := range r.Rows {
		if !resp.item(resp.rowEntry(row)) {
			break
		}

		shown++
	}

	var end trailer

	end.counts = []attr{countAttr("rows", "shown", shown), plainAttr("truncated", r.Truncated || shown < len(r.Rows))}

	resp.close(end)

	return resp.out.String()
}

// rowEntry renders one result row: "- a | b" in text, an array in JSON.
func (dc *doc) rowEntry(row []Cell) string {
	cells := make([]string, len(row))

	for idx, cell := range row {
		att := cellAttr(cell)

		if dc.mode == modeJSON {
			cells[idx] = dc.jsonValue(att)
		} else {
			cells[idx] = dc.textValue(att)
		}
	}

	if dc.mode == modeJSON {
		return "[" + strings.Join(cells, ",") + "]"
	}

	return "- " + strings.Join(cells, cellSeparator)
}

// cellAttr is a result cell: text is stored data and framed; NULL, numbers
// and blob placeholders are not.
func cellAttr(cell Cell) attr {
	if !cell.Quoted {
		att := plainAttr("", cell.Text)
		att.literal = true

		return att
	}

	att := dataAttr("", cell.Text, math.MaxInt)
	if cell.Cut > 0 {
		att.suffix = cutMarker(cell.Cut)
	}

	return att
}
