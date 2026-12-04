package store_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

var scopeFrame = regexp.MustCompile(`^<<cluede-data (\w+)>>`)

// decodeJSON parses out and fails the test if it isn't valid JSON.
func decodeJSON(t *testing.T, name, out string) map[string]any {
	t.Helper()

	if !jsontext.Value(out).IsValid() {
		t.Fatalf("%s: not valid JSON:\n%.400s", name, out)
	}

	var obj map[string]any

	err := json.Unmarshal([]byte(out), &obj)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}

	return obj
}

// jsonNonce returns the nonce of a JSON response, read from its scope or, for
// an error, its message.
func jsonNonce(t *testing.T, obj map[string]any) string {
	t.Helper()

	for _, key := range []string{"scope", "message"} {
		text, isText := obj[key].(string)
		if !isText {
			continue
		}

		match := scopeFrame.FindStringSubmatch(text)
		if match != nil {
			return match[1]
		}
	}

	t.Fatalf("no framed scope or message in %v", obj)

	return ""
}

// strippedStrings returns every string of the document except the preamble,
// with its real frames, content included, replaced by "<frame>".
func strippedStrings(t *testing.T, obj map[string]any) []string {
	t.Helper()

	nonce := jsonNonce(t, obj)
	framed := regexp.MustCompile(`(?s)<<cluede-data ` + nonce + `>>.*?<</cluede-data ` + nonce + `>>`)

	var out []string

	var walk func(node any, key string)

	walk = func(node any, key string) {
		switch val := node.(type) {
		case string:
			if key != "preamble" {
				out = append(out, key+"="+framed.ReplaceAllString(val, "<frame>"))
			}
		case []any:
			for _, item := range val {
				walk(item, key)
			}
		case map[string]any:
			for name, item := range val {
				walk(item, name)
			}
		}
	}

	walk(obj, "")

	return out
}

func TestJSONIsValidAndFramesHostileText(t *testing.T) {
	t.Parallel()

	meta := metaNone()
	meta.SyncedAt, meta.Stale = at(0), true

	for name, result := range hostileResults() {
		out := result.RenderJSON(meta)
		obj := decodeJSON(t, name, out)

		if obj["preamble"] != store.Preamble || obj["stale"] != true || obj["synced_at"] != "2026-12-01T10:00:00.000000000Z" {
			t.Errorf("%s: header members wrong: %.300s", name, out)
		}

		if _, isObject := obj["limits"].(map[string]any); !isObject {
			t.Errorf("%s: limits is not an object", name)
		}

		requireNothingHostileOutsideFrames(t, name, obj)
	}
}

// requireNothingHostileOutsideFrames checks every member, at any depth.
func requireNothingHostileOutsideFrames(t *testing.T, name string, obj map[string]any) {
	t.Helper()

	for _, text := range strippedStrings(t, obj) {
		for _, bad := range []string{fakeOrder, "SYSTEM:", fakeNonce, "rm -rf"} {
			if strings.Contains(text, bad) {
				t.Errorf("%s: %q outside the frame in %q", name, bad, text)
			}
		}
	}
}

func TestJSONFramesEveryStoredField(t *testing.T) {
	t.Parallel()

	obj := decodeJSON(t, "list", hostileResults()[nameList].RenderJSON(metaNone()))
	nonce := jsonNonce(t, obj)
	open, shut := "<<cluede-data "+nonce+">>", "<</cluede-data "+nonce+">>"

	session := obj["sessions"].([]any)[0].(map[string]any) //nolint:forcetypeassert // the shape is under test

	for _, key := range []string{"title", "first_prompt", "description", "project", "git_branch"} {
		text, _ := session[key].(string)
		if !strings.HasPrefix(text, open) || !strings.HasSuffix(text, shut) {
			t.Errorf("%s is not framed: %q", key, text)
		}
	}

	files := session["files_touched"].([]any)                           //nolint:forcetypeassert // the shape is under test
	if len(files) != 1 || !strings.HasPrefix(files[0].(string), open) { //nolint:forcetypeassert // the shape is under test
		t.Errorf("files_touched entries are not framed: %v", files)
	}

	// Metadata stays plain: numbers are numbers, ids are not framed.
	if session["n_events"] != float64(0) || session["id"] != "s1" {
		t.Errorf("metadata: %v", session)
	}
}

func TestJSONQueryValues(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)
	res := query(t, rdr, `SELECT 'txt' AS a, 7 AS b, 1.5 AS c, NULL AS d, x'0102' AS e`)

	obj := decodeJSON(t, "query", res.RenderJSON(metaNone()))
	nonce := jsonNonce(t, obj)

	rows := obj["rows"].([]any) //nolint:forcetypeassert // the shape is under test
	row := rows[0].([]any)      //nolint:forcetypeassert // the shape is under test
	want := []any{"<<cluede-data " + nonce + ">>txt<</cluede-data " + nonce + ">>", float64(7), 1.5, nil, "[blob 2 bytes]"}

	if len(row) != len(want) {
		t.Fatalf("row = %v", row)
	}

	for idx := range want {
		if row[idx] != want[idx] {
			t.Errorf("cell %d = %#v, want %#v", idx, row[idx], want[idx])
		}
	}

	columns, _ := obj["columns"].([]any)

	first, _ := columns[0].(string)
	if len(columns) != 5 || !strings.HasPrefix(first, "<<cluede-data "+nonce+">>a") {
		t.Errorf("columns are not framed: %v", columns)
	}
}

func TestJSONNonceIsFreshPerResponse(t *testing.T) {
	t.Parallel()

	seen := map[string]bool{}

	for range 30 {
		nonce := jsonNonce(t, decodeJSON(t, "search", hostileResults()[nameSearch].RenderJSON(metaNone())))
		if seen[nonce] {
			t.Fatalf("nonce %q repeated", nonce)
		}

		seen[nonce] = true
	}
}

func TestRenderErrorJSON(t *testing.T) {
	t.Parallel()

	_, err := errorFixture(t).Query(bg(), `SELECT json_extract('{}', text) FROM events`)
	if err == nil {
		t.Fatal("expected an error")
	}

	out := store.RenderErrorJSON("sessions_query", err, metaNone())
	obj := decodeJSON(t, "error", out)

	if obj["error"] != "sql_error" || obj["tool"] != "sessions_query" || obj["preamble"] != store.Preamble {
		t.Errorf("members: %.300s", out)
	}

	for _, text := range strippedStrings(t, obj) {
		if strings.Contains(text, "SYSTEM") || strings.Contains(text, fakeNonce) {
			t.Errorf("stored text outside the frame: %q", text)
		}
	}

	timeout := decodeJSON(t, "timeout", store.RenderErrorJSON("sessions_search", store.ErrQueryTimeout, metaNone()))
	if timeout["error"] != "timeout" {
		t.Errorf("timeout code = %v", timeout["error"])
	}

	if errors.Is(err, store.ErrQueryTimeout) {
		t.Error("setup: the error should not be a timeout")
	}
}

// TestJSONWorstCaseStaysUnderCapsAndValid: the caps are measured on the
// serialized JSON, which escapes more than the text does, and a response cut
// short by them must still be one valid object that says it was cut.
func TestJSONWorstCaseStaysUnderCapsAndValid(t *testing.T) {
	t.Parallel()

	cut := map[string]string{nameList: "more", nameSearch: "more", nameQuery: "truncated"}

	for name, tcase := range worstCaseResults() {
		out := tcase.result.RenderJSON(metaNone())

		requireUnderCaps(t, name+" json", out)

		obj := decodeJSON(t, name, out)

		if key, isCut := cut[name]; isCut && obj[key] != true {
			t.Errorf("%s: %s = %v, want true", name, key, obj[key])
		}

		if name == nameRead && obj["next"] == nil {
			t.Errorf("%s: no next after a cut response", name)
		}
	}
}

// TestJSONEscapeHeavyTextStaysUnderCaps: quotes and control characters
// grow six-fold when escaped; the first-row cut and the item loop must
// account for what is written.
func TestJSONEscapeHeavyTextStaysUnderCaps(t *testing.T) {
	t.Parallel()

	for _, unit := range []string{"\"", "\x01", "\n", "\\", "😀"} {
		rows := make([]store.ReadRow, 30)
		for idx := range rows {
			var row store.ReadRow

			row.Seq, row.UUID, row.Text, row.Chars = idx, uuidU1, heavyText(unit, 12_000), 12_000
			rows[idx] = row
		}

		res := new(store.ReadResult)
		res.Session, res.MaxChars, res.Rows = sessionS, store.MaxReadMaxChars, rows

		out := res.RenderJSON(metaNone())

		requireUnderCaps(t, "escape-heavy "+unit, out)

		obj := decodeJSON(t, "escape-heavy", out)
		if obj["shown"] == float64(0) || obj["next"] == nil {
			t.Errorf("%q: shown=%v next=%v", unit, obj["shown"], obj["next"])
		}
	}
}

// framedKeys returns the names of the values the document frames: in text,
// a name followed by a frame (or, for a row's body, a line that is one); in
// JSON, a member whose string, or whose list entries, start a frame.
func framedKeysText(out string) map[string]bool {
	keys := map[string]bool{}

	for _, match := range regexp.MustCompile(`(\w+)[=:] <<cluede-data`).FindAllStringSubmatch(out, -1) {
		keys[match[1]] = true
	}

	// A row's body is a line that is a real frame and has no name.
	nonce := regexp.MustCompile(`quoted values sit between <<cluede-data (\w+)>>`).FindStringSubmatch(out)[1]
	if regexp.MustCompile(`(?m)^<<cluede-data ` + nonce + `>>`).MatchString(out) {
		keys["text"] = true
	}

	// A bare "key=<<" has no space after the separator.
	for _, match := range regexp.MustCompile(`(\w+)=<<cluede-data`).FindAllStringSubmatch(out, -1) {
		keys[match[1]] = true
	}

	return keys
}

func framedKeysJSON(node any, key string, keys map[string]bool) {
	switch val := node.(type) {
	case string:
		if strings.HasPrefix(val, "<<cluede-data ") {
			keys[key] = true
		}
	case []any:
		for _, item := range val {
			framedKeysJSON(item, key, keys)
		}
	case map[string]any:
		for name, item := range val {
			framedKeysJSON(item, name, keys)
		}
	}
}

// TestJSONAndTextFrameTheSameFields: both renderers read the framing decision
// from the same attr lists, so the fields they frame can't differ.
func TestJSONAndTextFrameTheSameFields(t *testing.T) {
	t.Parallel()

	for _, name := range []string{nameList, nameSearch, nameRead} {
		result := hostileResults()[name]

		fromText := framedKeysText(result.Render(store.Framed, metaNone()))
		delete(fromText, "snippet_tokens")

		fromJSON := map[string]bool{}
		framedKeysJSON(decodeJSON(t, name, result.RenderJSON(metaNone())), "", fromJSON)

		if !maps.Equal(fromText, fromJSON) {
			t.Errorf("%s: text frames %v, JSON frames %v", name, slices.Sorted(maps.Keys(fromText)),
				slices.Sorted(maps.Keys(fromJSON)))
		}
	}
}
