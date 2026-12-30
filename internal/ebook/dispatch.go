package ebook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/Toshik1978/ebook"
)

// traits is what folio adds to a format the library reads.
type traits struct {
	// rank orders the files of one book: higher is preferred. Ranks are stored
	// in books.cover_prio, so their values must stay stable.
	rank int
	// describes is false when the format is never read for descriptions.
	describes bool
}

// formatTraits holds the traits by stored format label.
var formatTraits = map[ebook.Format]traits{ //nolint:gochecknoglobals // read-only lookup table
	ebook.FormatEPUB: {rank: 4, describes: true},
	ebook.FormatFB2:  {rank: 3, describes: true},
	ebook.FormatMOBI: {rank: 2, describes: true},
	ebook.FormatAZW:  {rank: 2, describes: true},
	ebook.FormatAZW3: {rank: 2, describes: true},
	ebook.FormatPDF:  {rank: 1, describes: false},
}

// CrashReporter is told about a parser panic the library recovered. It never
// receives the source's file name: that is catalog content. ReportCrash reports
// whether the crash was queued as a message.
type CrashReporter interface {
	ReportCrash(place, detail string, recovered any, stack []byte) bool
}

// Dispatcher reads book files through the library and answers folio's questions
// about their formats. The composition root builds one and injects it.
type Dispatcher struct {
	readMetadata func(ctx context.Context, src Source) (ebook.Metadata, error)
	readCover    func(ctx context.Context, src Source) ([]byte, error)
	reporter     CrashReporter // optional; told about recovered parser panics
}

// Option configures a Dispatcher built by NewStandardDispatcher.
type Option func(*Dispatcher)

// WithCrashReporter makes the Dispatcher report each recovered parser panic.
func WithCrashReporter(r CrashReporter) Option {
	return func(d *Dispatcher) { d.reporter = r }
}

// NewStandardDispatcher builds a Dispatcher over the library's readers.
func NewStandardDispatcher(opts ...Option) *Dispatcher {
	d := &Dispatcher{readMetadata: ebook.ReadMetadata, readCover: ebook.ReadCover}
	for _, opt := range opts {
		opt(d)
	}

	return d
}

// Metadata reads the bibliographic metadata of src; the extension of src.Name
// selects the format. An error matches exactly one kind (see ReasonOf); a parser
// panic arrives as a *PanicError and is reported.
func (d *Dispatcher) Metadata(ctx context.Context, log *slog.Logger, src Source) (Metadata, error) {
	log.Debug("--> read book metadata", slog.String("name", src.Name))
	defer log.Debug("<-- read book metadata", slog.String("name", src.Name))

	m, err := d.readMetadata(ctx, src)
	if err != nil {
		return Metadata{}, d.failed("metadata", src, err)
	}

	return Metadata{
		Title:        m.Title,
		Authors:      m.Authors,
		Genres:       m.Subjects,
		Annotation:   m.Description,
		Series:       m.Series,
		SeriesNumber: m.SeriesIndex,
		Language:     m.Language,
		Publisher:    m.Publisher,
		Year:         m.Year,
		Pages:        m.Pages,
		Identifiers:  m.Identifiers,
	}, nil
}

// Cover reads the cover image of src, returning (nil, nil) when the file has
// none. Errors are as for Metadata.
func (d *Dispatcher) Cover(ctx context.Context, log *slog.Logger, src Source) ([]byte, error) {
	log.Debug("--> read book cover", slog.String("name", src.Name))
	defer log.Debug("<-- read book cover", slog.String("name", src.Name))

	cover, err := d.readCover(ctx, src)
	if err != nil {
		return nil, d.failed("cover", src, err)
	}

	return cover, nil
}

// Rank returns the preference rank of the stored format label (e.g. "epub",
// "azw3"); higher is preferred among a book's files. Unknown labels rank 0.
func (*Dispatcher) Rank(format string) int { return traitsOf(format).rank }

// Describes reports whether files of the stored format label are read for
// descriptions. Unknown labels report false.
func (*Dispatcher) Describes(format string) bool { return traitsOf(format).describes }

// Extensions returns every extension that is read, sorted.
func (*Dispatcher) Extensions() []string { return ebook.Extensions() }

// Supported reports whether path has an extension that is read.
func (*Dispatcher) Supported(path string) bool {
	_, ok := ebook.FormatOf(path)
	return ok
}

// Format returns the normalized file-format label for path (e.g. "epub", "fb2",
// "mobi"). The ".fb2.zip" wrapper normalizes to "fb2". Returns "" for
// unsupported extensions.
func (*Dispatcher) Format(path string) string {
	f, _ := ebook.FormatOf(path)
	return string(f)
}

// failed reports a parser panic and names the source in the read error err.
func (d *Dispatcher) failed(what string, src Source, err error) error {
	var pe *PanicError
	if d.reporter != nil && errors.As(err, &pe) {
		d.reporter.ReportCrash("book-file reading", string(pe.Format)+" parser, "+what+" read", pe.Value, pe.Stack)
	}

	return fmt.Errorf("read %s of %s: %w", what, src.Name, err)
}

// traitsOf returns the traits of a stored format label, zero when unknown.
func traitsOf(format string) traits { return formatTraits[ebook.Format(strings.ToLower(format))] }
