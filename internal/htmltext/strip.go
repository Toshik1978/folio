// Package htmltext reduces the HTML/XML fragments that book descriptions are
// stored as to plain text. StripMarkup feeds the FTS index (at sync time and on
// the lazy backfill — one implementation, so a given annotation yields identical
// books_fts tokens whichever path indexed it) and the MCP tools.
package htmltext

import (
	"encoding/xml"
	"errors"
	"html"
	"io"
	"regexp"
	"strings"
)

// ftsEntities maps the named HTML entities (beyond the five XML built-ins) that
// the standard-library XML decoder cannot resolve on its own. The single curly
// quotes become the ASCII apostrophe, so that search matches regardless of the
// quote style used in the source.
var ftsEntities = map[string]string{ //nolint:gochecknoglobals // read-only lookup table
	"nbsp": " ", "ndash": "–", "mdash": "—",
	"lsquo": "'", "rsquo": "'",
	"ldquo": "“", "rdquo": "”",
	"copy": "©", "reg": "®", "trade": "™",
	"hellip": "…", "bull": "•", "middot": "·",
	"laquo": "«", "raquo": "»",
	"euro": "€", "pound": "£", "yen": "¥", "cent": "¢",
}

// StripMarkup reduces an HTML/XML annotation to plain text for FTS indexing.
// The rich original is stored in books.annotation; this is used only for the
// books_fts table.
//
// It uses an XML token decoder to properly resolve named HTML entities
// (e.g. &mdash;, &nbsp;, &ldquo;). If the input is malformed and the decoder
// fails, it falls back to a regex strip with basic entity unescaping.
func StripMarkup(s string) string {
	if s == "" {
		return ""
	}
	if result, ok := stripMarkupXML(s); ok {
		return result
	}

	return stripMarkupRegex(s)
}

// stripMarkupXML walks XML tokens and collects only CharData. ok is false on
// any decode error so the caller's regex fallback sees the whole input — a
// partial-prefix return would silently drop the tail of malformed annotations
// from FTS.
func stripMarkupXML(s string) (string, bool) {
	dec := xml.NewDecoder(strings.NewReader("<root>" + s + "</root>"))
	dec.Entity = ftsEntities
	var b strings.Builder
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", false
		}
		if cd, ok := tok.(xml.CharData); ok {
			text := strings.TrimSpace(string(cd))
			if text == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(text)
		}
	}

	return b.String(), true
}

var markupTag = regexp.MustCompile(`<[^>]*>`)

// stripMarkupRegex is the fallback for malformed HTML that breaks the XML
// decoder. It handles only the five standard HTML entities + numeric refs.
func stripMarkupRegex(s string) string {
	s = markupTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}
