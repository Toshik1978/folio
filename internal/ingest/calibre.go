package ingest

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"github.com/Toshik1978/ebook/calibre"

	"github.com/Toshik1978/folio/internal/db/dbq"
)

// calibrePagesColumn is the label of the custom column folio takes a book's page
// count from. It is not Calibre's own count (calibre.Book.Pages).
const calibrePagesColumn = "pages"

// CalibreParser imports a Calibre library by listing its metadata.db, which is
// only ever read. library.Path points at the library root directory (the folder
// containing metadata.db); book files and cover images are resolved relative to
// it.
type CalibreParser struct {
	log    *slog.Logger
	reader bookReader
}

// NewCalibreParser builds the Calibre library parser. reader (typically the
// standard ebook.Dispatcher) orders a book's formats through its Rank and
// re-checks broken-read records after each sync.
func NewCalibreParser(log *slog.Logger, reader bookReader) *CalibreParser { //nolint:iface // tests inject a fake reader
	return &CalibreParser{log: log, reader: reader}
}

// Checkpoint fingerprints the library's metadata.db, which Calibre rewrites on
// any change, so the engine can skip an unchanged library.
func (*CalibreParser) Checkpoint(library dbq.Library) (string, error) {
	return fileCheckpoint(filepath.Join(library.Path, "metadata.db"))
}

// RecheckReadFailures runs the broken-read re-check on its own, for a sync the
// engine skipped because metadata.db did not change. See recheckReadFailures.
func (c *CalibreParser) RecheckReadFailures(ctx context.Context, library dbq.Library, db *sql.DB) (int, error) {
	return recheckReadFailures(ctx, c.log, db, c.reader, library)
}

// Sync imports one record per (book, format). The listing is complete or an
// error, so a failed read never looks like a smaller library to the pruning.
func (c *CalibreParser) Sync(
	ctx context.Context,
	library dbq.Library,
	db *sql.DB,
	covers CoverStore,
	r Reporter,
) (Result, error) {
	books, err := calibre.List(ctx, library.Path)
	if err != nil {
		return Result{}, fmt.Errorf("list calibre library: %w", err)
	}

	total := 0
	for i := range books {
		total += len(books[i].Formats)
	}
	if total > 0 {
		r.SetTotal(total)
	}

	return runReconcile(ctx, db, covers, library, r, c.log, c.reader, func(ctx context.Context, rc *reconciler) error {
		for i := range books {
			if err := upsertCalibreBook(ctx, rc, library, &books[i]); err != nil {
				return err
			}
		}

		return nil
	})
}

// upsertCalibreBook upserts one record per format of book. Only the first
// carries the cover, so a book of several formats reads and saves it once.
func upsertCalibreBook(ctx context.Context, rc *reconciler, library dbq.Library, book *calibre.Book) error {
	if len(book.Formats) == 0 {
		return nil
	}
	rec := calibreRecord(library.ID, book)
	rec.Cover = readCalibreCover(library.Path, book.CoverPath)
	for _, f := range book.Formats {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("calibre import canceled: %w", err)
		}
		rec.SourcePath, rec.FileFormat, rec.FileSize = f.Path, f.Name, f.Size
		if err := rc.upsert(ctx, rec); err != nil {
			return err
		}
		rec.Cover = nil
	}

	return nil
}

// calibreRecord maps what the formats of a book share onto a bookRecord.
func calibreRecord(libraryID int64, book *calibre.Book) bookRecord {
	rec := bookRecord{
		LibraryID:   libraryID,
		LibraryKey:  fmt.Sprintf("calibre:%d", book.ID),
		Title:       book.Title,
		Genres:      book.Tags,
		Annotation:  book.Description,
		Series:      book.Series,
		Publisher:   book.Publisher,
		Pages:       calibrePages(book.CustomColumns),
		Identifiers: fromEbookIdentifiers(book.Identifiers),
	}
	for _, a := range book.Authors {
		rec.Authors = append(rec.Authors, a.Name)
	}
	if len(book.Languages) > 0 {
		rec.Language = normalizeLang(book.Languages[0])
	}
	if book.Series != "" {
		rec.SeriesNumber = nullFloat(book.SeriesIndex, true)
	}
	if !book.Published.IsZero() {
		rec.Year = book.Published.Year()
	}
	if !book.Added.IsZero() {
		rec.AddedAt = book.Added.Unix()
	}
	// Two points make a star; a lone half star would round to a "valid 0"
	// outside the 1..5 range, so it counts as unrated.
	if stars := book.Rating / 2; stars > 0 {
		rec.Rating = sql.NullInt64{Int64: int64(stars), Valid: true}
	}

	return rec
}

// calibrePages returns the positive page count of the "pages" custom column, or
// 0 when the book has none.
func calibrePages(columns []calibre.CustomColumn) int {
	for _, c := range columns {
		if c.Label != calibrePagesColumn || len(c.Values) == 0 {
			continue
		}
		if n, err := strconv.Atoi(c.Values[0]); err == nil && n > 0 {
			return n
		}
	}

	return 0
}

// readCalibreCover returns the image at path, relative to the library folder, or
// nil when the book has none or it cannot be read.
func readCalibreCover(libraryPath, path string) []byte {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(libraryPath, filepath.FromSlash(path)))
	if err != nil {
		return nil
	}

	return data
}
