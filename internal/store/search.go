package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ncruces/go-sqlite3" //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
)

// Search parameter limits and formatting.
const (
	DefaultSearchLimit = 20
	MaxSearchLimit     = 50
	// SnippetTokens is the snippet length FTS5 is asked for.
	SnippetTokens = 32
	// MaxSnippetChars bounds a snippet in characters. One FTS5 token can be
	// a whole base64 blob, so the token count alone doesn't bound the size.
	MaxSnippetChars = 600
	// MaxAlsoIn bounds the also_in list of one hit.
	MaxAlsoIn = 10
	// maxGroupRows bounds how many rows one search reads while it waits for
	// the copies of the boundary hit's score to run out.
	maxGroupRows = 4000
	// MaxSearchQueryBytes and MaxSearchQueryTerms cap the query. FTS5 plans
	// every term, so thousands of them run for seconds. A term is a
	// whitespace-separated field, the unit the quoting retry works on.
	MaxSearchQueryBytes = 1000
	MaxSearchQueryTerms = 64
)

// ErrQueryTooLong reports a search query over [MaxSearchQueryBytes] bytes or
// [MaxSearchQueryTerms] terms.
var ErrQueryTooLong = errors.New("store: query too long")

// SearchParams are the sessions_search parameters.
type SearchParams struct {
	// Query is FTS5 syntax.
	Query string
	// Project is as in [ListParams]. It is ignored when Session is set.
	Project string
	// Session restricts the search to one session id, subagent or main. It
	// overrides the project default.
	Session      string
	Since, Until string
	// Kinds keeps only events of these kinds.
	Kinds []string
	// ExcludeSubagents drops events of subagent sessions.
	ExcludeSubagents bool
	Limit            int
}

// Hit is one search result. Copies of the same (uuid, block, part) in other
// sessions are collapsed into the best-ranked one and named in AlsoIn.
type Hit struct {
	Session string
	UUID    string
	Block   int
	Part    int
	Seq     int
	TS      string
	Kind    string
	Tool    string
	// Score is bm25; lower is better.
	Score   float64
	Snippet string
	// rowid and schema locate the event, to compute its snippet once the
	// winners are known.
	rowid  int64
	schema string
	// AlsoIn lists up to [MaxAlsoIn] other sessions that hold a copy;
	// AlsoInMore counts the ones not listed.
	AlsoIn     []string
	AlsoInMore int
}

// SearchResult is the answer to [Reader.Search].
type SearchResult struct {
	// Scope is the project scope the query used, or "session:<id>".
	Scope string
	Limit int
	// Query is what the caller sent. QueryUsed is set when FTS5 rejected it
	// and the search ran on the quoted form instead.
	Query     string
	QueryUsed string
	Hits      []Hit
	// More reports that more hits matched than Limit.
	More bool
}

// checkQuery rejects an empty query and one over the size limits.
func checkQuery(query string) error {
	if strings.TrimSpace(query) == "" {
		return ErrEmptyQuery
	}

	terms := len(strings.Fields(query))
	if len(query) <= MaxSearchQueryBytes && terms <= MaxSearchQueryTerms {
		return nil
	}

	return fmt.Errorf("%w: %d bytes and %d terms; the limits are %d bytes and %d terms",
		ErrQueryTooLong, len(query), terms, MaxSearchQueryBytes, MaxSearchQueryTerms)
}

// Search runs an FTS5 query ranked by bm25 over the shared index and, when
// the reader holds one, the isolated index.
//
// If FTS5 rejects the query as malformed (unquoted '.', '/' and '-' are syntax
// errors), Search retries once with every whitespace-separated term quoted and
// reports the rewrite in QueryUsed. A query over [MaxSearchQueryBytes] bytes
// or [MaxSearchQueryTerms] terms fails with [ErrQueryTooLong].
func (r *Reader) Search(ctx context.Context, params SearchParams) (*SearchResult, error) {
	ctx, done, err := r.read.begin(ctx, opTimeout)
	if err != nil {
		return nil, err
	}

	defer done()

	err = checkQuery(params.Query)
	if err != nil {
		return nil, err
	}

	res := new(SearchResult)
	res.Limit = clampLimit(params.Limit, DefaultSearchLimit, MaxSearchLimit)
	res.Query = params.Query

	var filter clauses

	scope, err := r.searchFilter(&filter, params)
	if err != nil {
		return nil, err
	}

	res.Scope = scope

	match := params.Query

	found, err := r.searchAll(&filter, match, res.Limit)
	if isFTSSyntax(err) {
		res.QueryUsed = quoteTerms(params.Query)
		match = res.QueryUsed

		found, err = r.searchAll(&filter, match, res.Limit)
		if isFTSSyntax(err) {
			return nil, fmt.Errorf("%w: %w", ErrBadQuery, err)
		}
	}

	if err != nil {
		return nil, interrupted(ctx, err)
	}

	res.Hits = finishHits(found.groups)

	// More also when the row cap ended the scan: hits past it were never
	// looked at.
	res.More = len(res.Hits) > res.Limit || found.capped
	if len(res.Hits) > res.Limit {
		res.Hits = res.Hits[:res.Limit]
	}

	err = r.fillSnippets(res.Hits, match)
	if err != nil {
		return nil, interrupted(ctx, err)
	}

	return res, nil
}

// searchFilter builds the WHERE terms for params and returns the scope label.
func (r *Reader) searchFilter(filter *clauses, params SearchParams) (string, error) {
	var scope string

	if params.Session != "" {
		filter.add("e.session_id = ?", params.Session)

		scope = "session:" + params.Session
	} else {
		scope = r.projectClause(filter, params.Project)

		if params.ExcludeSubagents {
			filter.add("s.kind = 'main'")
		}
	}

	err := filter.timeRange("e.ts", "e.ts", params.Since, params.Until)
	if err != nil {
		return "", err
	}

	if len(params.Kinds) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(params.Kinds)), ",")
		filter.add("e.kind IN ("+marks+")", toAny(params.Kinds)...)
	}

	return scope, nil
}

// found is what the ranking pass of a search read.
type found struct {
	groups []*group
	// capped reports that the row cap stopped a scan before its rows ran out.
	capped bool
}

// searchAll searches every schema the reader holds and merges the groups.
func (r *Reader) searchAll(filter *clauses, query string, limit int) (found, error) {
	merged := map[hitKey]*group{}

	var out found

	for _, schema := range r.schemas {
		groups, capped, err := r.searchSchema(schema, filter, query, limit)
		if err != nil {
			return out, err
		}

		out.capped = out.capped || capped

		for _, grp := range groups {
			old, seen := merged[grp.key]
			if seen {
				old.absorb(grp)
			} else {
				merged[grp.key] = grp
			}
		}
	}

	out.groups = make([]*group, 0, len(merged))
	for _, grp := range merged {
		out.groups = append(out.groups, grp)
	}

	return out, nil
}

type hitKey struct {
	uuid        string
	block, part int
}

// group is a hit with the sessions that hold a copy of the same text.
type group struct {
	key    hitKey
	best   Hit
	others []string
}

func newGroup(hit Hit) *group {
	return &group{key: hitKey{uuid: hit.UUID, block: hit.Block, part: hit.Part}, best: hit, others: nil}
}

func (grp *group) absorb(other *group) {
	if hitLess(other.best, grp.best) {
		grp.best, other.best = other.best, grp.best
	}

	grp.others = append(grp.others, other.best.Session)
	grp.others = append(grp.others, other.others...)
}

func hitLess(a, b Hit) bool {
	return cmp.Or(cmp.Compare(a.Score, b.Score), cmp.Compare(a.TS, b.TS), cmp.Compare(a.Session, b.Session)) < 0
}

// collector groups the rows of one schema's search as they stream in.
//
// Rows arrive in bm25 order. Copies of one (uuid, block, part) have identical
// text and so identical scores, but rows that tie on score come back in any
// order. The collector therefore keeps reading past the limit+1'th group until
// the score gets strictly worse, so no copy of a hit that will be returned is
// cut off at the boundary.
type collector struct {
	limit    int
	groups   []*group
	byKey    map[hitKey]*group
	boundary float64
	rows     int
	capped   bool
}

// add takes the next row and reports whether to keep reading.
func (col *collector) add(hit Hit) bool {
	if len(col.groups) > col.limit && hit.Score > col.boundary {
		return false
	}

	if col.rows >= maxGroupRows {
		col.capped = true

		return false
	}

	col.rows++

	grp := newGroup(hit)

	existing, seen := col.byKey[grp.key]
	if seen {
		existing.absorb(grp)

		return true
	}

	col.byKey[grp.key] = grp
	col.groups = append(col.groups, grp)

	if len(col.groups) == col.limit+1 {
		col.boundary = hit.Score
	}

	return true
}

// searchSchema is the ranking pass: it reads the score and key of every
// match, in rank order, but not the snippet. snippet() is the expensive
// column, and ORDER BY needs the whole result before it can return a row, so
// putting it in this select would compute it for every match instead of for
// the few that win; [Reader.fillSnippets] does that.
func (r *Reader) searchSchema(schema string, filter *clauses, query string, limit int) ([]*group, bool, error) {
	// FTS5 tables can't be aliased: "FROM events_fts AS f WHERE f MATCH ..."
	// is an error, so the bare table name carries MATCH and bm25, qualified
	// only in FROM. The ORDER BY tie-breakers make the order of equal scores
	// the same on every run, which matters when the row cap ends the scan.
	sql := `SELECT e.session_id, e.uuid, e.block, e.part, e.seq, e.ts, e.kind, e.tool, bm25(events_fts) AS score, e.id
FROM ` + qualify(schema, "events_fts") + `
JOIN ` + qualify(schema, "events") + ` e ON e.id = events_fts.rowid
JOIN ` + qualify(schema, "sessions") + ` s ON s.id = e.session_id
WHERE events_fts MATCH ?` + filter.where() + ` ORDER BY score, e.ts, e.session_id, e.id`

	col := collector{limit: limit, groups: nil, byKey: map[hitKey]*group{}, boundary: 0, rows: 0, capped: false}

	err := eachRow(r.read.conn, sql, func(cur *cursor) bool {
		hit := scanHit(cur)
		hit.schema = schema

		return col.add(hit)
	}, slices.Concat([]any{query}, filter.args)...)

	return col.groups, col.capped, err
}

// fillSnippets is the second pass: snippet() for the hits that won, in one
// statement per schema.
//
// The unary plus keeps the rowid test from being handed to FTS5. As a bare
// "rowid IN (...)" SQLite probes FTS5 once per value, and each probe of a
// prefix query such as 'a*' rebuilds the expansion of every matching term
// (1.2 s each on 200 000 rows); the plus makes it a filter on one scan.
func (r *Reader) fillSnippets(hits []Hit, query string) error {
	for _, schema := range r.schemas {
		byRowid := map[int64]int{}
		args := []any{query}

		for idx, hit := range hits {
			if hit.schema == schema {
				byRowid[hit.rowid] = idx

				args = append(args, hit.rowid)
			}
		}

		if len(byRowid) == 0 {
			continue
		}

		marks := strings.TrimSuffix(strings.Repeat("?,", len(byRowid)), ",")
		sql := `SELECT events_fts.rowid, snippet(events_fts, 0, '[', ']', '…', ` + strconv.Itoa(SnippetTokens) + `)
FROM ` + qualify(schema, "events_fts") + ` WHERE events_fts MATCH ? AND +events_fts.rowid IN (` + marks + `)`

		err := eachRow(r.read.conn, sql, func(cur *cursor) bool {
			rowid := cur.wide()
			hits[byRowid[rowid]].Snippet = clean(cur.text(), MaxSnippetChars)

			return true
		}, args...)
		if err != nil {
			return err
		}
	}

	return nil
}

// scanHit reads a row of the searchSchema select, which has no snippet.
func scanHit(cur *cursor) Hit {
	var hit Hit

	hit.Session = cur.text()
	hit.UUID = cur.text()
	hit.Block = cur.integer()
	hit.Part = cur.integer()
	hit.Seq = cur.integer()
	hit.TS = cur.text()
	hit.Kind = cur.text()
	hit.Tool = cur.text()
	hit.Score = cur.float()
	hit.rowid = cur.wide()

	return hit
}

// finishHits turns groups into hits in rank order, with AlsoIn filled in.
func finishHits(groups []*group) []Hit {
	hits := make([]Hit, 0, len(groups))

	for _, grp := range groups {
		hit := grp.best

		others := slices.Compact(slices.Sorted(slices.Values(grp.others)))
		others = slices.DeleteFunc(others, func(id string) bool { return id == hit.Session })

		hit.AlsoIn = others[:min(len(others), MaxAlsoIn)]
		hit.AlsoInMore = len(others) - len(hit.AlsoIn)

		hits = append(hits, hit)
	}

	slices.SortFunc(hits, func(a, b Hit) int {
		return cmp.Or(cmp.Compare(a.Score, b.Score), cmp.Compare(a.TS, b.TS), cmp.Compare(a.Session, b.Session),
			cmp.Compare(a.UUID, b.UUID), cmp.Compare(a.Block, b.Block), cmp.Compare(a.Part, b.Part))
	})

	return hits
}

// isFTSSyntax reports whether err is FTS5 rejecting the MATCH expression: a
// syntax error, an unterminated quote, or a "column:" prefix that names no
// column. The statement itself is fixed, so these can only come from the
// caller's query.
func isFTSSyntax(err error) bool {
	if err == nil || !errors.Is(err, sqlite3.ERROR) {
		return false
	}

	msg := err.Error()

	return strings.Contains(msg, "fts5:") || strings.Contains(msg, "no such column") ||
		strings.Contains(msg, "unterminated string")
}

// quoteTerms quotes each whitespace-separated term for FTS5, doubling any
// embedded quote, so punctuation can't be parsed as syntax.
func quoteTerms(query string) string {
	terms := strings.Fields(query)
	for idx, term := range terms {
		terms[idx] = `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
	}

	return strings.Join(terms, " ")
}

func toAny(strs []string) []any {
	out := make([]any, len(strs))
	for idx, str := range strs {
		out[idx] = str
	}

	return out
}
