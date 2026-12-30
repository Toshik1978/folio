package ebook

import (
	"context"
	"os"
	"slices"
	"strings"

	"github.com/Toshik1978/ebook"
)

type dispatchSuite struct {
	baseSuite
}

// failingDispatcher returns a Dispatcher whose reads fail with err.
func failingDispatcher(err error, opts ...Option) *Dispatcher {
	d := NewStandardDispatcher(opts...)
	d.readMetadata = func(context.Context, Source) (ebook.Metadata, error) { return ebook.Metadata{}, err }
	d.readCover = func(context.Context, Source) ([]byte, error) { return nil, err }

	return d
}

// TestRealParserPlainErrorIsMalformed proves a parser's plain (unsentinelled)
// error — here zip.NewReader rejecting a non-zip — classifies as corrupt.
func (s *dispatchSuite) TestRealParserPlainErrorIsMalformed() {
	data := []byte("this is not a zip archive")
	src := Source{Name: "broken.epub", R: strings.NewReader(string(data)), Size: int64(len(data))}

	_, err := s.d.Metadata(context.Background(), s.log, src)
	s.Require().ErrorIs(err, ErrMalformed)
	reason, ok := ReasonOf(err)
	s.True(ok)
	s.Equal(ReasonCorrupt, reason)
}

func (s *dispatchSuite) TestSourceUnsupportedFormat() {
	for _, name := range []string{"x.xyz", "something.zip", "no_ext"} {
		s.Run(name, func() {
			src := Source{Name: name, R: strings.NewReader(""), Size: 0}
			_, err := s.d.Metadata(context.Background(), s.log, src)
			s.Require().ErrorContains(err, "unsupported format")
			s.Require().ErrorContains(err, name)
			_, err = s.d.Cover(context.Background(), s.log, src)
			s.Require().ErrorContains(err, "unsupported format")
			s.Require().ErrorContains(err, name)
		})
	}
}

func (s *dispatchSuite) TestSourceRoutesByExtension() {
	tests := []struct {
		file  string
		title string
	}{
		{"test.epub", "Test EPUB Book"},
		{"test.fb2", "Test FB2 Book"},
		{"test.fb2.zip", "Test FB2 Book"},
		{"test.mobi", "Test MOBI Book"},
		{"test.azw3", "Test AZW3 Book"},
		{"test.pdf", "Test PDF Book"},
	}

	for _, tt := range tests {
		s.Run(tt.file, func() {
			m, err := s.d.Metadata(context.Background(), s.log, s.open(s.fixture(tt.file)))
			s.Require().NoError(err)
			s.Equal(tt.title, m.Title)

			c, err := s.d.Cover(context.Background(), s.log, s.open(s.fixture(tt.file)))
			s.Require().NoError(err)
			s.NotEmpty(c)
		})
	}
}

func (s *dispatchSuite) TestRankAndDescribes() {
	d := NewStandardDispatcher()
	s.Greater(d.Rank("epub"), d.Rank("fb2"))
	s.Greater(d.Rank("fb2"), d.Rank("mobi"))
	s.Equal(d.Rank("mobi"), d.Rank("azw3"))
	s.Equal(d.Rank("mobi"), d.Rank("azw"))
	s.Greater(d.Rank("azw3"), d.Rank("pdf"))
	s.Positive(d.Rank("pdf"))
	s.Zero(d.Rank("xyz"))
	s.Zero(d.Rank(""))

	s.True(d.Describes("epub"))
	s.True(d.Describes("fb2"))
	s.True(d.Describes("azw3"))
	s.False(d.Describes("pdf"))
	s.False(d.Describes("xyz"))
}

func (s *dispatchSuite) TestExtensions() {
	got := NewStandardDispatcher().Extensions()
	s.Equal([]string{".azw", ".azw3", ".epub", ".fb2", ".fb2.zip", ".mobi", ".pdf"}, got)
	s.True(slices.IsSorted(got))
}

func (s *dispatchSuite) TestContentType() {
	tests := map[string]string{
		"epub":    "application/epub+zip",
		"fb2":     "application/x-fictionbook+xml",
		"mobi":    "application/x-mobipocket-ebook",
		"azw":     "application/x-mobipocket-ebook",
		"azw3":    "application/x-mobipocket-ebook",
		"pdf":     "application/pdf",
		"EPUB":    "application/epub+zip",
		"unknown": "application/octet-stream",
		"":        "application/octet-stream",
	}
	for format, want := range tests {
		s.Equal(want, ContentType(format), format)
	}
}

// TestSourceIOFromFileIsRetryable proves a read error from an OpenFile source
// reaches the caller as ErrSourceIO, not as malformed content.
func (s *dispatchSuite) TestSourceIOFromFileIsRetryable() {
	src, c, err := OpenFile(s.fixture("test.epub"))
	s.Require().NoError(err)
	f, ok := c.(*os.File)
	s.Require().True(ok)
	s.Require().NoError(f.Close()) // reads now fail on the closed descriptor

	_, err = s.d.Metadata(context.Background(), s.log, src)
	s.Require().ErrorIs(err, ErrSourceIO)
	_, ok = ReasonOf(err)
	s.False(ok)
}

func (s *dispatchSuite) TestSupportedAndFormat() {
	s.True(s.d.Supported("book.epub"))
	s.True(s.d.Supported("book.FB2.ZIP"))
	s.False(s.d.Supported("book.xyz"))
	s.False(s.d.Supported("no_ext"))

	s.Equal("epub", s.d.Format("book.epub"))
	s.Equal("fb2", s.d.Format("book.fb2.zip"))
	s.Equal("mobi", s.d.Format("book.mobi"))
	s.Empty(s.d.Format("book.xyz"))
}

// recordingReporter captures what the dispatcher hands a CrashReporter.
type recordingReporter struct {
	place, detail string
	recovered     any
	stack         []byte
	calls         int
}

func (r *recordingReporter) ReportCrash(place, detail string, recovered any, stack []byte) bool {
	r.calls++
	r.place, r.detail, r.recovered, r.stack = place, detail, recovered, stack

	return true
}

// TestPanicReportsCrash proves a parser panic is classified as crashed and
// reported once per read, without the file name.
func (s *dispatchSuite) TestPanicReportsCrash() {
	crash := &PanicError{Value: "kaboom", Stack: []byte("stack"), Format: ebook.FormatEPUB}
	src := Source{Name: "secret-title.epub"}
	rep := &recordingReporter{}
	d := failingDispatcher(crash, WithCrashReporter(rep))

	_, err := d.Metadata(context.Background(), s.log, src)
	reason, ok := ReasonOf(err)
	s.True(ok)
	s.Equal(ReasonCrashed, reason)
	s.Equal(1, rep.calls)
	s.Equal("book-file reading", rep.place)
	s.Equal("epub parser, metadata read", rep.detail)
	s.Equal("kaboom", rep.recovered)
	s.Equal([]byte("stack"), rep.stack)

	_, err = d.Cover(context.Background(), s.log, src)
	s.Require().ErrorIs(err, crash)
	s.Equal(2, rep.calls)
	s.Equal("epub parser, cover read", rep.detail)

	_, err = failingDispatcher(crash).Metadata(context.Background(), s.log, src)
	s.Require().ErrorIs(err, crash, "a dispatcher without a reporter still returns the crash")
}

// TestOtherErrorsAreNotReported proves only panics reach the reporter, and that
// the kind of an error survives.
func (s *dispatchSuite) TestOtherErrorsAreNotReported() {
	rep := &recordingReporter{}
	for _, want := range []error{ErrSourceIO, ErrTooLarge, ErrMalformed, context.Canceled} {
		d := failingDispatcher(want, WithCrashReporter(rep))
		_, err := d.Metadata(context.Background(), s.log, Source{Name: "x.epub"})
		s.Require().ErrorIs(err, want)
		_, err = d.Cover(context.Background(), s.log, Source{Name: "x.epub"})
		s.Require().ErrorIs(err, want)
	}
	s.Zero(rep.calls)
}

// TestMetadataMapsEveryField guards the field-by-field copy: a library field
// that is not carried over shows up as a zero value.
func (s *dispatchSuite) TestMetadataMapsEveryField() {
	d := NewStandardDispatcher()
	d.readMetadata = func(context.Context, Source) (ebook.Metadata, error) {
		return ebook.Metadata{
			Title: "t", Authors: []string{"a"}, Subjects: []string{"g"}, Description: "d",
			Series: "s", SeriesIndex: 1.5, Language: "en", Publisher: "p", Year: 2001, Pages: 7,
			Identifiers: []Identifier{{Type: IdentifierISBN, Value: "1"}},
		}, nil
	}
	got, err := d.Metadata(context.Background(), s.log, Source{Name: "x.epub"})
	s.Require().NoError(err)
	s.Equal(Metadata{
		Title: "t", Authors: []string{"a"}, Genres: []string{"g"}, Annotation: "d",
		Series: "s", SeriesNumber: 1.5, Language: "en", Publisher: "p", Year: 2001, Pages: 7,
		Identifiers: []Identifier{{Type: IdentifierISBN, Value: "1"}},
	}, got)
}

// TestEveryReadFormatHasTraits guards against a library release that reads a
// new format folio has not ranked yet.
func (s *dispatchSuite) TestEveryReadFormatHasTraits() {
	for _, ext := range s.d.Extensions() {
		s.Positive(s.d.Rank(s.d.Format("book"+ext)), ext)
	}
}
