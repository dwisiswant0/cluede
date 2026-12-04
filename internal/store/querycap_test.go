package store_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func TestSearchRejectsAnOversizedQuery(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)

	cases := map[string]string{
		"too many bytes": strings.Repeat("a", store.MaxSearchQueryBytes+1),
		"too many terms": strings.TrimSpace(strings.Repeat("a ", store.MaxSearchQueryTerms+1)),
		"thousands":      strings.TrimSpace(strings.Repeat("walrus OR ", 3000)),
	}

	for name, text := range cases {
		_, err := rdr.Search(bg(), forQuery(text))
		if !errors.Is(err, store.ErrQueryTooLong) {
			t.Errorf("%s: err = %v, want ErrQueryTooLong", name, err)

			continue
		}

		for _, limit := range []string{strconv.Itoa(store.MaxSearchQueryBytes), strconv.Itoa(store.MaxSearchQueryTerms)} {
			if !strings.Contains(err.Error(), limit) {
				t.Errorf("%s: the error doesn't name the limit %s: %v", name, limit, err)
			}
		}
	}
}

func TestSearchAcceptsAQueryAtTheLimits(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)

	terms := strings.TrimSpace(strings.Repeat("walrus ", store.MaxSearchQueryTerms))

	_, err := rdr.Search(bg(), forQuery(terms))
	if err != nil {
		t.Errorf("%d terms: %v", store.MaxSearchQueryTerms, err)
	}

	_, err = rdr.Search(bg(), forQuery(strings.Repeat("a", store.MaxSearchQueryBytes)))
	if err != nil {
		t.Errorf("%d bytes: %v", store.MaxSearchQueryBytes, err)
	}
}

func TestSearchEchoesTheQueryLimits(t *testing.T) {
	t.Parallel()

	res := search(t, queryFixture(t), forQuery("walrus"))

	for _, out := range []string{res.Render(store.Framed, metaNone()), res.RenderJSON(metaNone())} {
		for _, want := range []string{"query_bytes", "query_terms"} {
			if !strings.Contains(out, want) {
				t.Errorf("limits lack %s:\n%.600s", want, out)
			}
		}
	}

	obj := decodeJSON(t, "search", res.RenderJSON(metaNone()))

	limits, _ := obj["limits"].(map[string]any)
	if limits["query_bytes"] != float64(store.MaxSearchQueryBytes) {
		t.Errorf("limits = %v", limits)
	}

	if limits["query_terms"] != float64(store.MaxSearchQueryTerms) {
		t.Errorf("limits = %v", limits)
	}
}

func TestRenderErrorCodesForTheNewErrors(t *testing.T) {
	t.Parallel()

	for code, err := range map[string]error{
		"query_too_long": store.ErrQueryTooLong, "bad_uuid": store.ErrBadUUID, "ambiguous_uuid": store.ErrAmbiguousUUID,
		"invalid_params": store.ErrInvalidParams,
	} {
		if out := store.RenderError(store.Framed, "t", err, metaNone()); !strings.Contains(out, "error: "+code+"\n") {
			t.Errorf("%s: %s", code, out)
		}
	}
}
