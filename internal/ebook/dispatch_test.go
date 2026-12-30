package ebook

import (
	"context"
	"log/slog"
	"path/filepath"

	"github.com/Toshik1978/ebook"
	"github.com/stretchr/testify/suite"
)

type dispatchSuite struct {
	suite.Suite

	log *slog.Logger
	d   *Dispatcher
}

func (s *dispatchSuite) SetupTest() {
	s.log = slog.New(slog.DiscardHandler)
	s.d = NewStandardDispatcher()
}

// failingDispatcher returns a Dispatcher whose reads fail with err.
func failingDispatcher(err error, opts ...Option) *Dispatcher {
	d := NewStandardDispatcher(opts...)
	d.readMetadata = func(context.Context, Source) (ebook.Metadata, error) { return ebook.Metadata{}, err }
	d.readCover = func(context.Context, Source) ([]byte, error) { return nil, err }

	return d
}

// TestReadsThroughTheLibrary is the one read of a real file: it proves the
// dispatcher is wired to the library. What is read from each format is tested
// there.
func (s *dispatchSuite) TestReadsThroughTheLibrary() {
	src, c, err := OpenFile(filepath.Join("testdata", "test.epub"))
	s.Require().NoError(err)
	defer func() { _ = c.Close() }()

	m, err := s.d.Metadata(context.Background(), s.log, src)
	s.Require().NoError(err)
	s.Equal("Test EPUB Book", m.Title)

	cover, err := s.d.Cover(context.Background(), s.log, src)
	s.Require().NoError(err)
	s.NotEmpty(cover)
}

// TestRankAndDescribes pins the exact ranks: they are stored in books.cover_prio.
func (s *dispatchSuite) TestRankAndDescribes() {
	ranks := map[string]int{"epub": 4, "fb2": 3, "mobi": 2, "azw": 2, "azw3": 2, "pdf": 1, "EPUB": 4, "xyz": 0, "": 0}
	for format, want := range ranks {
		s.Equal(want, s.d.Rank(format), format)
	}

	for _, format := range []string{"epub", "fb2", "mobi", "azw", "azw3"} {
		s.True(s.d.Describes(format), format)
	}
	s.False(s.d.Describes("pdf"))
	s.False(s.d.Describes("xyz"))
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
