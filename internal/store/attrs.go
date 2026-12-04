package store

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"math"
	"strconv"
	"strings"
)

// An attr is one named value of a response or of one of its items. Both
// renderers, the text one and the JSON one, build their output from attrs, so
// whether a value is stored text (framed) or metadata (plain) is decided once,
// where the attr is made.
type attrKind int

const (
	// kindPlain is metadata: ids, counts, timestamps, scores. It is printed
	// outside any frame, and strings are sanitized by [ident].
	kindPlain attrKind = iota
	// kindData is historical text. It is always framed.
	kindData
	// kindPlainList and kindDataList are lists of the two.
	kindPlainList
	kindDataList
)

// place is where the text renderer puts an attr in an item.
type place int

const (
	// inline attrs follow the item's dash as key=value.
	inline place = iota
	// block attrs start a line of their own, indented, as key: value.
	block
	// body is the item's text, on the line after the item's other attrs.
	body
)

// attr fields are set through the constructors below.
type attr struct {
	key   string // JSON member name and, unless label is set, the text name
	label string
	kind  attrKind
	place place
	// val is the value of a plain attr: string, int, float64 or bool.
	val any
	// text is the value of a data attr.
	text string
	// suffix is plain text after a framed value, such as a cut marker.
	suffix string
	// items and more are a list's entries and the count left unlisted.
	items []string
	more  int
	// limit cuts a data value, or each entry of a data list, to this many
	// UTF-16 units.
	limit int
	// sep joins a list's entries in text.
	sep string
	// quote prints a plain string in text as a Go-quoted string.
	quote bool
	// literal is a plain string that is already a value: "NULL", a number.
	literal bool
	// omitEmpty leaves the attr out when its value is empty or false.
	omitEmpty bool
}

func newAttr(key string, kind attrKind) attr {
	var att attr

	att.key, att.label, att.kind = key, key, kind

	return att
}

// plainAttr is a metadata value.
func plainAttr(key string, val any) attr {
	att := newAttr(key, kindPlain)
	att.val = val

	return att
}

// optionalAttr is a metadata string that is left out when empty.
func optionalAttr(key, val string) attr {
	att := plainAttr(key, val)
	att.omitEmpty = true

	return att
}

// flagAttr is a metadata bool that is left out when false.
func flagAttr(key string, val bool) attr {
	att := plainAttr(key, val)
	att.omitEmpty = true

	return att
}

// dataAttr is stored text, cut to limit units.
func dataAttr(key, text string, limit int) attr {
	att := newAttr(key, kindData)
	att.text, att.limit = text, limit

	return att
}

// optionalData is stored text that is left out when empty.
func optionalData(key, text string, limit int) attr {
	att := dataAttr(key, text, limit)
	att.omitEmpty = true

	return att
}

// plainList is a list of metadata strings; more counts the ones not listed.
func plainList(key string, items []string, more int) attr {
	att := newAttr(key, kindPlainList)
	att.items, att.more, att.sep, att.omitEmpty = items, more, ",", true

	return att
}

// dataList is a list of stored text, each entry cut to limit units.
func dataList(key string, items []string, more, limit int) attr {
	att := newAttr(key, kindDataList)
	att.items, att.more, att.limit, att.sep, att.omitEmpty = items, more, limit, " ", true

	return att
}

// present reports whether the attr is printed.
func (att attr) present() bool {
	if !att.omitEmpty {
		return true
	}

	switch att.kind {
	case kindPlain:
		return att.val != "" && att.val != false
	case kindData:
		return att.text != ""
	case kindPlainList, kindDataList:
		return len(att.items) > 0
	}

	return true
}

// name is the attr's name in text.
func (att attr) name() string { return att.label }

// textValue renders the value for the text syntaxes.
func (dc *doc) textValue(att attr) string {
	switch att.kind {
	case kindData:
		return dc.capData(att.text, att.limit) + att.suffix
	case kindPlainList:
		parts := make([]string, len(att.items))
		for idx, item := range att.items {
			parts[idx] = ident(item)
		}

		return withMore(strings.Join(parts, att.sep), att.sep, att.more)
	case kindDataList:
		parts := make([]string, len(att.items))
		for idx, item := range att.items {
			parts[idx] = dc.capData(item, att.limit)
		}

		return withMore(strings.Join(parts, att.sep), att.sep, att.more)
	case kindPlain:
	}

	return plainText(att)
}

func withMore(list, sep string, more int) string {
	if more > 0 {
		return list + sep + "+" + strconv.Itoa(more)
	}

	return list
}

// plainText renders a plain value.
func plainText(att attr) string {
	switch val := att.val.(type) {
	case string:
		switch {
		case att.literal:
			return val
		case att.quote:
			return strconv.Quote(val)
		default:
			return ident(val)
		}
	case int:
		return strconv.Itoa(val)
	case float64:
		return strconv.FormatFloat(val, 'g', 4, 64)
	case bool:
		return strconv.FormatBool(val)
	}

	return ""
}

// listValues returns a list's entries as JSON strings.
func (dc *doc) listValues(att attr) []string {
	parts := make([]string, len(att.items))

	for idx, item := range att.items {
		if att.kind == kindDataList {
			parts[idx] = quote(dc.capData(item, att.limit))
		} else {
			parts[idx] = quote(ident(item))
		}
	}

	return parts
}

// jsonValue renders the value as JSON.
func (dc *doc) jsonValue(att attr) string {
	switch att.kind {
	case kindData:
		return quote(dc.capData(att.text, att.limit) + att.suffix)
	case kindPlainList, kindDataList:
		return "[" + strings.Join(dc.listValues(att), ",") + "]"
	case kindPlain:
	}

	return jsonPlain(att)
}

func jsonPlain(att attr) string {
	switch val := att.val.(type) {
	case string:
		if att.literal {
			return jsonLiteral(val)
		}

		return quote(ident(val))
	case int:
		return strconv.Itoa(val)
	case float64:
		if math.IsInf(val, 0) || math.IsNaN(val) {
			return "0"
		}

		return strconv.FormatFloat(val, 'g', 4, 64)
	case bool:
		return strconv.FormatBool(val)
	}

	return "null"
}

// jsonLiteral is the JSON form of a query value that is not stored text:
// NULL, a number, or the placeholder of a blob.
func jsonLiteral(text string) string {
	if text == "NULL" {
		return "null"
	}

	if text != "" && (text[0] == '-' || text[0] >= '0' && text[0] <= '9') && jsontext.Value(text).IsValid() {
		return text
	}

	return quote(text)
}

// quote is text as a JSON string. Everything passed in is valid UTF-8.
func quote(text string) string {
	out, err := jsontext.AppendQuote(nil, strings.ToValidUTF8(text, "�"))
	if err != nil {
		return `""`
	}

	return string(out)
}

// members writes the attrs as JSON members, each after a comma.
func (dc *doc) members(list []attr) {
	for _, att := range list {
		if !att.present() {
			continue
		}

		dc.put("," + quote(att.key) + ":" + dc.jsonValue(att))

		if att.more > 0 && (att.kind == kindPlainList || att.kind == kindDataList) {
			dc.put("," + quote(att.key+"_more") + ":" + strconv.Itoa(att.more))
		}
	}
}

// openJSON writes the opening of a JSON response: the members every response
// has and, for one with items, the limits, extras and the open array.
func (dc *doc) openJSON(hdr head, limits []attr) {
	dc.put("{" + quote("preamble") + ":" + quote(Preamble))
	dc.members([]attr{plainAttr("tool", hdr.tool)})

	if hdr.scoped {
		dc.members([]attr{dataAttr("scope", hdr.scope, scopeChars)})
	}

	dc.members([]attr{plainAttr("synced_at", synced(hdr.meta)), plainAttr("stale", hdr.meta.Stale)})

	if hdr.array == "" {
		return
	}

	parts := make([]string, len(limits))
	for idx, lim := range limits {
		parts[idx] = quote(lim.key) + ":" + dc.jsonValue(lim)
	}

	dc.put("," + quote("limits") + ":{" + strings.Join(parts, ",") + "}")
	dc.members(hdr.extras)
	dc.put("," + quote(hdr.array) + ":[")
}

// closeJSON closes the items array and the object.
func (dc *doc) closeJSON(end trailer) {
	dc.put("]")

	for _, count := range end.counts {
		dc.members([]attr{plainAttr(count.key, count.val)})
	}

	if end.note != "" {
		dc.members([]attr{plainAttr("note", end.note)})
	}

	if end.paged {
		dc.put("," + quote("next") + ":")

		if end.next == nil {
			dc.put("null")
		} else {
			dc.put("{")

			for idx, pos := range end.next {
				if idx > 0 {
					dc.put(",")
				}

				dc.put(quote(pos.key) + ":" + dc.jsonValue(pos))
			}

			dc.put("}")
		}
	}

	dc.put("}")
}

// entry renders the attrs of one item: a text line or block, or a JSON object.
func (dc *doc) entry(list []attr) string {
	if dc.mode == modeJSON {
		return dc.jsonEntry(list)
	}

	var text strings.Builder

	text.WriteString("-")

	for _, att := range list {
		if !att.present() {
			continue
		}

		value := dc.textValue(att)

		switch att.place {
		case inline:
			text.WriteString(" " + att.name() + "=" + value)
		case block:
			text.WriteString("\n  " + att.name() + ": " + value)
		case body:
			text.WriteString("\n" + value)
		}
	}

	return text.String()
}

func (dc *doc) jsonEntry(list []attr) string {
	var members []string

	for _, att := range list {
		if !att.present() {
			continue
		}

		members = append(members, quote(att.key)+":"+dc.jsonValue(att))

		if att.more > 0 {
			members = append(members, quote(att.key+"_more")+":"+strconv.Itoa(att.more))
		}
	}

	return "{" + strings.Join(members, ",") + "}"
}

// parseList reads a stored JSON array of strings; text that isn't one is a
// single entry.
func parseList(stored string) []string {
	if stored == "" {
		return nil
	}

	var items []string

	err := jsonv2.Unmarshal([]byte(stored), &items)
	if err != nil {
		return []string{stored}
	}

	return items
}

// listAttr is a stored JSON array of strings as a data list. It lists entries
// while they fit limit units, each cut to limit, and counts the rest.
func listAttr(key, stored string, limit int) attr {
	items := parseList(stored)
	used := 0

	for idx, item := range items {
		used += units(truncate(item, limit)) + 1
		if used > limit && idx > 0 {
			return dataList(key, items[:idx], len(items)-idx, limit)
		}
	}

	return dataList(key, items, 0, limit)
}
