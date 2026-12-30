// Package ebook is folio's view of the github.com/Toshik1978/ebook library,
// which reads the book files. It re-exports the parts folio uses under folio's
// names and adds what the library leaves to its callers: the metadata type that
// online providers can add a cover to, the preference ranks of the formats, the
// reasons stored for unreadable books, debug logging and crash reports.
package ebook

import (
	"archive/zip"
	"io"

	"github.com/Toshik1978/ebook"
)

const (
	// IdentifierISBN is the canonical type label for ISBN identifiers.
	IdentifierISBN = ebook.IdentifierISBN
	// IdentifierAmazon is the canonical type label for Amazon ASIN identifiers
	// (ingest normalizes amazon-asin/mobi-asin/asin to this).
	IdentifierAmazon = "amazon"

	// MaxEntryBytes is the production cap on the inflated bytes OpenZipEntry may
	// hold for one archive entry. Callers pass it explicitly so tests can lower it.
	MaxEntryBytes = ebook.MaxEntryBytes

	// ReaderVersion identifies the current reading logic. A stored broken-read
	// record skips the read (ingest's readBook gate) only while its reader
	// version equals ReaderVersion, so a library release that raises it
	// re-checks every recorded book.
	ReaderVersion = ebook.ReaderVersion
)

// Source is the random-access view of one book file. Name carries the file name
// (its extension selects the format); R serves the bytes [0, Size).
type Source = ebook.Source

// Identifier is a typed external book identifier (e.g. {"isbn", "978-..."}).
type Identifier = ebook.Identifier

// Metadata is the bibliographic description of one book. The Dispatcher never
// sets Cover (it is read separately through Cover); online providers fill it.
type Metadata struct {
	Title        string
	Authors      []string
	Genres       []string
	Annotation   string
	Series       string
	SeriesNumber float64 // series index, 0 if unknown
	Language     string
	Publisher    string
	Year         int // publication year, 0 if unknown
	Pages        int // page count, 0 if unknown
	Identifiers  []Identifier
	Cover        []byte
}

// OpenFile opens a plain file read-only. Its read errors match ErrSourceIO;
// open and stat errors keep their cause (for example fs.ErrNotExist) and do not.
// The caller closes the returned Closer.
func OpenFile(name string) (Source, io.Closer, error) {
	return ebook.OpenFile(name) //nolint:wrapcheck // a re-export; the library names the file
}

// OpenZipEntry returns a Source over a zip entry that inflates lazily into
// memory. Holding more than limit bytes returns ErrTooLarge. The returned Closer
// releases the decompressor and the buffer.
func OpenZipEntry(f *zip.File, limit int64) (Source, io.Closer) { return ebook.OpenZipEntry(f, limit) }

// TagIO wraps r so that its read errors other than io.EOF match ErrSourceIO.
func TagIO(r io.ReaderAt) io.ReaderAt { return ebook.TagReadErrors(r) }

// ParseYear extracts the first four-digit year from a date string, or 0 when
// there is none or it is implausible (below 1000).
func ParseYear(s string) int { return ebook.ParseYear(s) }

// LooksLikeISBN reports whether s, stripped of hyphens and spaces, is a valid
// ISBN-10 or ISBN-13.
func LooksLikeISBN(s string) bool { return ebook.ValidISBN(s) }

// ContentType maps a stored format label to its MIME type, falling back to
// application/octet-stream for unknown labels.
func ContentType(format string) string { return ebook.Format(format).MediaType() }
