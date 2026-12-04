package cli

import (
	"context"
	"flag"
	"strconv"
	"strings"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Tool names, as the MCP server calls them; they head the rendered output.
const (
	toolList   = "sessions_list"
	toolSearch = "sessions_search"
	toolRead   = "sessions_read"
	toolQuery  = "sessions_query"
)

// result is what every query returns: it renders itself as text or JSON.
type result interface {
	Render(format store.Format, meta store.Meta) string
	RenderJSON(meta store.Meta) string
}

// ask is one query against an open reader.
type ask func(ctx context.Context, rdr *store.Reader) (result, error)

// answer opens the index, runs the query and prints the rendered result. An
// error from the query goes through the renderer to stdout, like the MCP
// tools' errors, with exit 1; an error before the query, such as a missing
// index, goes to stderr.
//
// The text format depends on who reads stdout: a terminal gets plain text,
// anything else the untrusted-data frame, because an agent that runs cluede
// through a shell reads a pipe. asJSON overrides both.
func (a *app) answer(ctx context.Context, tool string, asJSON bool, asking ask) int {
	set, err := a.setup()
	if err != nil {
		return a.fail("%v", err)
	}

	rdr, meta, err := a.openReader(ctx, set)
	if err != nil {
		return a.setupError(err)
	}

	defer func() { _ = rdr.Close() }()

	format := a.format()

	res, err := asking(ctx, rdr)

	switch {
	case err != nil && asJSON:
		sayf(a.env.Stdout, "%s", store.RenderErrorJSON(tool, err, meta))
	case err != nil:
		sayf(a.env.Stdout, "%s", store.RenderError(format, tool, err, meta))
	case asJSON:
		sayf(a.env.Stdout, "%s", res.RenderJSON(meta))
	default:
		sayf(a.env.Stdout, "%s", res.Render(format, meta))
	}

	if err != nil {
		return exitFail
	}

	return exitOK
}

// scopeFlags are the flags list and search share.
type scopeFlags struct {
	project, since, until string
	limit                 int
}

// jsonFlag registers --json.
func jsonFlag(flags *flag.FlagSet) *bool {
	return flags.Bool("json", false, "print JSON, with transcript text in the untrusted-data frame")
}

func (s *scopeFlags) register(flags *flag.FlagSet, defaultLimit int) {
	flags.StringVar(&s.project, "project", "",
		`project path or part of one; "*" for all projects (default: the working directory's project)`)
	flags.StringVar(&s.since, "since", "", "only sessions or events at or after this RFC 3339 time or YYYY-MM-DD date")
	flags.StringVar(&s.until, "until", "", "only sessions or events before this RFC 3339 time or YYYY-MM-DD date")
	flags.IntVar(&s.limit, "limit", defaultLimit, "maximum number of results")
}

func (a *app) list(ctx context.Context, args []string) int {
	var (
		params   store.ListParams
		scope    scopeFlags
		subagent bool
	)

	flags := a.flags("list")
	scope.register(flags, store.DefaultListLimit)
	flags.StringVar(&params.Parent, "parent", "", "only the subagents of this session id")
	flags.BoolVar(&subagent, "subagents", false, "include subagent sessions")
	asJSON := jsonFlag(flags)

	_, code, done := a.parse(flags, args, 0, 0)
	if done {
		return code
	}

	params.Project, params.Since, params.Until, params.Limit = scope.project, scope.since, scope.until, scope.limit
	params.IncludeSubagents = subagent

	return a.answer(ctx, toolList, *asJSON, func(ctx context.Context, rdr *store.Reader) (result, error) {
		return rdr.List(ctx, params)
	})
}

func (a *app) search(ctx context.Context, args []string) int {
	var (
		params store.SearchParams
		scope  scopeFlags
		kinds  string
		agents bool
	)

	flags := a.flags("search")
	scope.register(flags, store.DefaultSearchLimit)
	flags.StringVar(&params.Session, "session", "", "search only this session id, main or subagent; overrides --project")
	flags.StringVar(&kinds, "kinds", "",
		"only events of these comma-separated kinds, such as prompt,reply,tool_call,tool_result")
	flags.BoolVar(&agents, "subagents", true, "include subagent sessions; --subagents=false drops them")
	asJSON := jsonFlag(flags)

	words, code, done := a.parse(flags, args, 1, -1)
	if done {
		return code
	}

	params.Query = strings.Join(words, " ")
	params.Project, params.Since, params.Until, params.Limit = scope.project, scope.since, scope.until, scope.limit
	params.Kinds = splitList(kinds)
	params.ExcludeSubagents = !agents

	err := params.Validate()
	if err != nil {
		return a.usageError(flags, err)
	}

	return a.answer(ctx, toolSearch, *asJSON, func(ctx context.Context, rdr *store.Reader) (result, error) {
		return rdr.Search(ctx, params)
	})
}

func (a *app) read(ctx context.Context, args []string) int {
	var (
		params                  store.ReadParams
		around, from, last      optInt
		uuid                    string
		before, after, maxChars int
		fromPart                int
	)

	flags := a.flags("read")
	flags.StringVar(&uuid, "uuid", "", "center the window on the event with this uuid")
	flags.Var(&around, "around", "center the window on this seq")
	flags.Var(&from, "from", "start at this seq")
	flags.IntVar(&fromPart, "from-part", 0,
		"with --from, start at this part of a long event, as the from_part of a \"next:\" line gives it")
	flags.Var(&last, "to", "with --from, stop after this seq")
	flags.IntVar(&before, "rows-before", store.DefaultReadBefore, "rows of context before --uuid or --around")
	flags.IntVar(&after, "rows-after", store.DefaultReadAfter, "rows of context after --uuid or --around")
	flags.IntVar(&maxChars, "max-chars", store.DefaultReadMaxChars,
		"character budget for all rows (at most "+strconv.Itoa(store.MaxReadMaxChars)+")")

	asJSON := jsonFlag(flags)

	ids, code, done := a.parse(flags, args, 1, 1)
	if done {
		return code
	}

	params.Session, params.UUID = ids[0], uuid
	params.AroundSeq, params.FromSeq, params.ToSeq = around.ptr(), from.ptr(), last.ptr()
	params.FromPart, params.Before, params.After, params.MaxChars = fromPart, &before, &after, maxChars

	err := params.Validate()
	if err != nil {
		return a.usageError(flags, err)
	}

	return a.answer(ctx, toolRead, *asJSON, func(ctx context.Context, rdr *store.Reader) (result, error) {
		return rdr.Read(ctx, params)
	})
}

func (a *app) sql(ctx context.Context, args []string) int {
	flags := a.flags("sql")
	asJSON := jsonFlag(flags)

	words, code, done := a.parse(flags, args, 1, -1)
	if done {
		return code
	}

	statement := strings.Join(words, " ")

	return a.answer(ctx, toolQuery, *asJSON, func(ctx context.Context, rdr *store.Reader) (result, error) {
		return rdr.Query(ctx, statement)
	})
}

// optInt is an int flag that remembers whether it was given: seq 0 is a real
// position, so no int value can mean "unset".
type optInt struct {
	val int
	set bool
}

func (o *optInt) String() string {
	if o == nil || !o.set {
		return ""
	}

	return strconv.Itoa(o.val)
}

func (o *optInt) Set(text string) error {
	val, err := strconv.Atoi(text)
	if err != nil {
		return err //nolint:wrapcheck // flag prints it with the flag's name
	}

	o.val, o.set = val, true

	return nil
}

func (o *optInt) ptr() *int {
	if !o.set {
		return nil
	}

	return &o.val
}

// splitList splits a comma-separated flag value, dropping blanks.
func splitList(text string) []string {
	var list []string

	for item := range strings.SplitSeq(text, ",") {
		if item = strings.TrimSpace(item); item != "" {
			list = append(list, item)
		}
	}

	return list
}
