package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"

	dbf "github.com/Toshik1978/folio/internal/db"
	"github.com/Toshik1978/folio/internal/db/dbq"
	"github.com/Toshik1978/folio/internal/ebook"
	"github.com/Toshik1978/folio/internal/ingest"
)

// manualCoverPrio pins a user-supplied cover in books.cover_prio. It sits far
// above every format rank (ebook.Dispatcher.Rank, max 4 for EPUB), so the
// importer's saveCoverIfBetter refuses to downgrade it on any later sync, and
// the on-disk file beats lazy extraction at serve time. A manual cover is therefore sticky everywhere.
const manualCoverPrio int64 = 1000

// maxCoverBytes caps an uploaded or fetched cover so a hostile or accidental
// huge body cannot exhaust memory on the low-spec target hosts.
const maxCoverBytes int64 = 10 << 20 // 10 MiB

// editRequest is the PUT /api/books/{id} body. An omitted field is left unchanged;
// one sent empty (null, "" or []) removes the stored value. Three fields cannot be
// removed: Title is required, an empty Authors list is refused when the book has
// authors, and a blank Language keeps the current one.
type editRequest struct {
	Title        string              `json:"title"`
	Authors      *[]string           `json:"authors"`
	Genres       clearable[[]string] `json:"genres"`
	Series       clearable[string]   `json:"series"`
	SeriesNumber clearable[float64]  `json:"series_number"`
	Year         clearable[int]      `json:"year"`
	Publisher    clearable[string]   `json:"publisher"`
	Language     string              `json:"language"`
	Annotation   clearable[string]   `json:"annotation"`
	// Identifiers is the full desired set, used as an authoritative replacement
	// (add/change/delete in one save). A nil pointer means the field was omitted
	// and identifiers are left untouched; a non-nil (even empty) slice replaces
	// them — so an older client that never sends the field cannot wipe them.
	Identifiers *[]identifierInput `json:"identifiers"`
}

// clearable is a JSON field that tells an omitted value (Set is false) from an
// explicit null (Set is true, Valid is false).
type clearable[T any] struct {
	Value T
	Set   bool
	Valid bool
}

// UnmarshalJSON records that the field was sent, and whether it held a value.
func (c *clearable[T]) UnmarshalJSON(data []byte) error {
	c.Set = true
	if string(data) == "null" {
		return nil
	}
	if err := json.Unmarshal(data, &c.Value); err != nil {
		return fmt.Errorf("decode field: %w", err)
	}
	c.Valid = true

	return nil
}

// identifierInput is one (type, value) pair from the edit form.
type identifierInput struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

// saveManualCover writes user-supplied cover bytes for bookID and pins
// cover_prio to the manual sentinel. Unlike enrichment's saveEnrichedCover it
// does NOT defer to an existing local cover: the user explicitly chose this
// image, so it overwrites a PDF page-1 render or any prior cover. covers.Store
// validates and transcodes to JPEG inside Save, returning an error for
// non-image bytes — the caller maps that to a 400.
func (h *BooksHandler) saveManualCover(ctx context.Context, bookID int64, data []byte) error {
	if err := h.coverSaver.Save(bookID, data); err != nil {
		return fmt.Errorf("save cover: %w", err)
	}

	// Take the single-writer guard only around the DB write — the cover transcode
	// and file write above must not serialize behind it.
	params := dbq.UpdateBookCoverPrioParams{CoverPrio: manualCoverPrio, ID: bookID}
	release, err := h.acquireWriteErr(ctx, h.writeGuard)
	if err != nil {
		return err // busy/cancelled; applyManualCover maps it via handleGuardErr
	}
	err = h.q.UpdateBookCoverPrio(ctx, params)
	release()
	if err != nil {
		return fmt.Errorf("pin cover prio: %w", err)
	}

	return nil
}

// uploadCover handles PUT /api/books/{id}/cover — set a book's cover from raw
// image bytes in the request body (file upload, clipboard paste, or drag-drop;
// all deliver bytes). It serializes against the lazy write-on-read tiers like
// applyMatch (409 on contention) and returns the updated book view.
func (h *BooksHandler) uploadCover(w http.ResponseWriter, r *http.Request) {
	if h.coverSaver == nil {
		h.writeError(w, http.StatusNotImplemented, "covers disabled")
		return
	}
	id, ok := intParam(r, "id")
	if !ok {
		h.writeError(w, http.StatusBadRequest, "invalid book id")
		return
	}
	if !h.claimLazy(id) {
		h.writeError(w, http.StatusConflict, "book is busy; retry shortly")
		return
	}
	defer h.releaseLazy(id)

	book, ok := h.loadBook(r.Context(), w, id)
	if !ok {
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxCoverBytes+1))
	if err != nil || int64(len(data)) > maxCoverBytes {
		h.writeError(w, http.StatusBadRequest, "cover too large or unreadable")
		return
	}
	h.applyManualCover(r.Context(), w, book, data)
}

// applyManualCover saves data as book's cover and writes the refreshed view, or
// a 400 when the bytes are not a decodable image. Shared by uploadCover and
// setCoverFromURL.
func (h *BooksHandler) applyManualCover(ctx context.Context, w http.ResponseWriter, book dbq.Book, data []byte) {
	if len(data) == 0 {
		h.writeError(w, http.StatusBadRequest, "empty cover")
		return
	}
	if err := h.saveManualCover(ctx, book.ID, data); err != nil {
		if h.handleGuardErr(w, err) {
			return // 503 (indexing) or client gone — not an image problem
		}
		// On these endpoints the body is user input the cover store just tried
		// to decode; the dominant failure is an invalid image, so report 400.
		h.log.Warn("save manual cover", slog.Int64("book", book.ID), slog.Any("error", err))
		h.writeError(w, http.StatusBadRequest, "invalid image")

		return
	}
	view, err := h.toSingleBookView(ctx, book)
	if err != nil {
		h.log.Error("render book", slog.Int64("book", book.ID), slog.Any("error", err))
		h.writeError(w, http.StatusInternalServerError, "failed to render book")
		return
	}
	h.writeJSON(w, http.StatusOK, view)
}

// loadBook fetches a book by id, writing a 404/500 and returning ok=false when
// it cannot. Shared by the manual edit/cover handlers.
func (h *BooksHandler) loadBook(ctx context.Context, w http.ResponseWriter, id int64) (dbq.Book, bool) {
	book, err := h.q.GetBook(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, http.StatusNotFound, "book not found")
		return dbq.Book{}, false
	}
	if err != nil {
		h.log.Error("get book", slog.Int64("book", id), slog.Any("error", err))
		h.writeError(w, http.StatusInternalServerError, "failed to load book")
		return dbq.Book{}, false
	}

	return book, true
}

// parseCoverURL decodes the JSON body of a cover-URL request and validates the
// scheme and host; it returns the raw URL string and true, or writes a 400 and
// returns false. Only http/https are accepted and the host must not resolve to a
// private/loopback/link-local address to prevent SSRF.
func (h *BooksHandler) parseCoverURL(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		URL string `json:"url"`
	}
	if err := decodeJSON(w, r, &body); err != nil || strings.TrimSpace(body.URL) == "" {
		h.writeError(w, http.StatusBadRequest, "missing url")
		return "", false
	}
	u, err := url.Parse(body.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		h.writeError(w, http.StatusBadRequest, "url must be http(s)")
		return "", false
	}
	if h.blockedHost(r.Context(), u.Host) {
		h.writeError(w, http.StatusBadRequest, "url host not allowed")
		return "", false
	}

	return body.URL, true
}

// setCoverFromURL handles POST /api/books/{id}/cover with body {"url":"…"} —
// the server downloads the image (http/https only, size-capped) and saves it as
// the book's cover. Used by the Phase 2 cover-search grid and by manual URL
// entry.
func (h *BooksHandler) setCoverFromURL(w http.ResponseWriter, r *http.Request) {
	if h.coverSaver == nil {
		h.writeError(w, http.StatusNotImplemented, "covers disabled")
		return
	}
	id, ok := intParam(r, "id")
	if !ok {
		h.writeError(w, http.StatusBadRequest, "invalid book id")
		return
	}
	rawURL, ok := h.parseCoverURL(w, r)
	if !ok {
		return
	}
	if !h.claimLazy(id) {
		h.writeError(w, http.StatusConflict, "book is busy; retry shortly")
		return
	}
	defer h.releaseLazy(id)

	book, ok := h.loadBook(r.Context(), w, id)
	if !ok {
		return
	}
	data, ok := h.fetchCover(r.Context(), w, rawURL)
	if !ok {
		return
	}
	h.applyManualCover(r.Context(), w, book, data)
}

// updateBook handles PUT /api/books/{id} — a manual metadata edit. It feeds the
// user's fields into the shared applyEnrichment(overwrite=true) engine, which
// relinks authors/series/genres, updates FTS, rebumps content_hash, and marks
// the book manually_matched so a later sync never reverts it.
func (h *BooksHandler) updateBook(w http.ResponseWriter, r *http.Request) {
	id, ok := intParam(r, "id")
	if !ok {
		h.writeError(w, http.StatusBadRequest, "invalid book id")
		return
	}
	req, ok := h.parseEdit(w, r)
	if !ok {
		return
	}
	if !h.claimLazy(id) {
		h.writeError(w, http.StatusConflict, "book is busy; retry shortly")
		return
	}
	defer h.releaseLazy(id)

	book, ok := h.loadBook(r.Context(), w, id)
	if !ok {
		return
	}
	authors, ok := h.editedAuthors(r.Context(), w, id, req.Authors)
	if !ok {
		return
	}
	meta := ebook.Metadata{
		Title:        strings.TrimSpace(req.Title),
		Authors:      authors,
		Genres:       req.Genres.Value,
		Series:       req.Series.Value,
		SeriesNumber: req.SeriesNumber.Value,
		Year:         req.Year.Value,
		Publisher:    req.Publisher.Value,
		Language:     strings.TrimSpace(req.Language),
		Annotation:   req.Annotation.Value,
	}
	// Apply the scalar edit and the identifier reconcile in ONE transaction so a
	// failure can never leave the book's fields updated but its identifiers stale.
	// Identifiers are reconciled here rather than inside the shared applyEnrichment
	// engine because the manual edit is the only authoritative-replacement path (it
	// may delete), whereas the engine — also used by Fix Match — only ever upserts.
	book, err := h.saveManualEdit(r.Context(), book, meta, req)
	if err != nil {
		if h.handleGuardErr(w, err) {
			return
		}
		h.log.Error("manual edit", slog.Int64("book", id), slog.Any("error", err))
		h.writeError(w, http.StatusInternalServerError, "failed to save edit")

		return
	}
	view, err := h.toSingleBookView(r.Context(), book)
	if err != nil {
		h.log.Error("render book", slog.Int64("book", id), slog.Any("error", err))
		h.writeError(w, http.StatusInternalServerError, "failed to render book")
		return
	}
	h.writeJSON(w, http.StatusOK, view)
}

// parseEdit decodes an edit body and checks its title, writing a 400 and
// returning ok=false when either is invalid.
func (h *BooksHandler) parseEdit(w http.ResponseWriter, r *http.Request) (editRequest, bool) {
	var req editRequest
	if err := decodeJSON(w, r, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid body")
		return editRequest{}, false
	}
	if strings.TrimSpace(req.Title) == "" {
		h.writeError(w, http.StatusBadRequest, "title is required")
		return editRequest{}, false
	}

	return req, true
}

// editedAuthors returns the non-blank authors of an edit (nil leaves the book's
// authors unchanged). It writes a 400 and returns ok=false when the edit would
// remove every author of a book that has some.
func (h *BooksHandler) editedAuthors(
	ctx context.Context, w http.ResponseWriter, bookID int64, sent *[]string,
) ([]string, bool) {
	if sent == nil {
		return nil, true
	}
	var authors []string
	for _, name := range *sent {
		if name = strings.TrimSpace(name); name != "" {
			authors = append(authors, name)
		}
	}
	if len(authors) > 0 {
		return authors, true
	}
	current, err := h.q.ListAuthorsForBook(ctx, bookID)
	if err != nil {
		h.log.Error("list authors", slog.Int64("book", bookID), slog.Any("error", err))
		h.writeError(w, http.StatusInternalServerError, "failed to load book")
		return nil, false
	}
	if len(current) > 0 {
		h.writeError(w, http.StatusBadRequest, "at least one author is required")
		return nil, false
	}

	return nil, true
}

// saveManualEdit applies a manual metadata edit — the scalar fields, the
// fields the user removed and, when req.Identifiers is non-nil, the full identifier replacement — in ONE transaction,
// so the edit commits or rolls back atomically and a failure can never leave the
// book's fields updated but its identifiers stale. Identifiers are reconciled
// here rather than inside the shared applyEnrichment engine because the manual
// edit is the only authoritative-replacement path (it may delete), whereas the
// engine — also used by Fix Match — only ever upserts. It returns book with any
// committed scalar change published.
func (h *BooksHandler) saveManualEdit(
	ctx context.Context,
	book dbq.Book,
	meta ebook.Metadata,
	req editRequest,
) (dbq.Book, error) {
	b := book
	changed := false
	// Bound the wait for the single-writer guard so a manual edit returns promptly
	// (mapped to 503 by the caller via handleGuardErr) during a long indexing run
	// instead of blocking past the WriteTimeout.
	ctx, cancel := context.WithTimeout(ctx, writeAcquireBudget)
	defer cancel()
	err := h.writeGuard.WithTx(ctx, h.db, func(tx *sql.Tx) error {
		q := dbq.New(tx)
		c, aErr := h.applyEnrichmentTx(ctx, q, tx, &b, meta, true, false)
		if aErr != nil {
			return aErr
		}
		removed, rErr := applyRemovalsTx(ctx, q, tx, &b, req)
		if rErr != nil {
			return rErr
		}
		changed = c || removed
		if req.Identifiers != nil {
			if iErr := reconcileIdentifiersTx(ctx, q, b.ID, *req.Identifiers); iErr != nil {
				return iErr
			}
		}
		if h.editTxHook != nil {
			return h.editTxHook()
		}

		return nil
	})
	if err != nil {
		return book, fmt.Errorf("save manual edit: %w", err)
	}
	if changed {
		return b, nil // publish only on a committed displayable change
	}

	return book, nil
}

// fetchCover downloads an image URL within the cover budget and size cap,
// writing a 502/400 and returning ok=false on failure.
func (h *BooksHandler) fetchCover(ctx context.Context, w http.ResponseWriter, rawURL string) ([]byte, bool) {
	ctx, cancel := context.WithTimeout(ctx, coverFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid url")
		return nil, false
	}
	resp, err := h.coverFetchClient.Do(req)
	if err != nil {
		h.writeError(w, http.StatusBadGateway, "failed to fetch cover")
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		h.writeError(w, http.StatusBadGateway, "cover host returned an error")
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCoverBytes+1))
	if err != nil || int64(len(data)) > maxCoverBytes {
		h.writeError(w, http.StatusBadGateway, "cover too large or unreadable")
		return nil, false
	}

	return data, true
}

// isBlockedIP reports whether ip is a private, loopback, link-local, or
// unspecified address — any of which must not be reachable via a user-supplied URL.
func isBlockedIP(ip net.IP) bool {
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified()
}

// isBlockedHost reports whether host resolves to any private, loopback,
// link-local, or unspecified address. It is the canonical SSRF guard used for
// both the initial URL and every redirect hop. ctx is used for the DNS lookup.
func isBlockedHost(ctx context.Context, host string) bool {
	// Strip port if present so LookupHost gets a bare hostname or IP.
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		// No port — host is already bare.
		h = host
	}

	addrs, err := net.DefaultResolver.LookupHost(ctx, h)
	if err != nil || len(addrs) == 0 {
		// Cannot resolve → treat as blocked to be safe.
		return true
	}

	for _, a := range addrs {
		ip := net.ParseIP(a)
		if ip == nil || isBlockedIP(ip) {
			return true
		}
	}

	return false
}

// reconcileIdentifiersTx replaces a book's entire identifier set with the user's
// submitted one, within the caller's transaction q. It cleans the input through
// the importer's rules (so a manually-typed ISBN lands canonical and useless
// schemes are dropped), then clears the existing rows and re-inserts the cleaned
// set — the only path allowed to delete identifiers. An empty input therefore
// clears them all, which is what a user who removed every row intends. It runs in
// updateBook's single edit transaction so the identifier change commits or rolls
// back together with the scalar edit.
func reconcileIdentifiersTx(ctx context.Context, q *dbq.Queries, bookID int64, in []identifierInput) error {
	raw := make([]ebook.Identifier, 0, len(in))
	for _, id := range in {
		raw = append(raw, ebook.Identifier{Type: id.Type, Value: id.Value})
	}
	cleaned := ingest.CleanIdentifiers(raw)

	if err := q.DeleteBookIdentifiers(ctx, bookID); err != nil {
		return fmt.Errorf("clear identifiers: %w", err)
	}
	for _, id := range cleaned {
		err := q.InsertBookIdentifier(ctx, dbq.InsertBookIdentifierParams{
			BookID: bookID, Type: id.Type, Value: id.Value,
		})
		if err != nil {
			return fmt.Errorf("insert identifier %s: %w", id.Type, err)
		}
	}

	return nil
}

// applyRemovalsTx stores what the shared applyEnrichment engine cannot express,
// because to it an empty value means "nothing to apply": the fields the user
// removed, and series number 0. It returns whether anything changed.
func applyRemovalsTx(
	ctx context.Context, q *dbq.Queries, x dbq.DBTX, b *dbq.Book, req editRequest,
) (bool, error) {
	next := withoutRemoved(*b, req)
	changed := next != *b
	if changed {
		err := q.UpdateBookOptionalFields(ctx, dbq.UpdateBookOptionalFieldsParams{
			SeriesID: next.SeriesID, SeriesNumber: next.SeriesNumber, Annotation: next.Annotation,
			Publisher: next.Publisher, PublisherFold: dbf.FoldNull(next.Publisher), Year: next.Year, ID: b.ID,
		})
		if err != nil {
			return false, fmt.Errorf("remove fields: %w", err)
		}
		if err := dbf.RefreshBookFTS(ctx, x, b.ID); err != nil {
			return false, fmt.Errorf("edit fts: %w", err)
		}
		*b = next
	}
	if req.Genres.Set && len(req.Genres.Value) == 0 {
		if err := q.DeleteBookGenres(ctx, b.ID); err != nil {
			return false, fmt.Errorf("remove genres: %w", err)
		}
		changed = true
	}

	return changed, nil
}

// withoutRemoved returns b without the scalar fields that req sent empty.
func withoutRemoved(b dbq.Book, req editRequest) dbq.Book {
	next := b
	if removed(req.Series) {
		next.SeriesID = sql.NullInt64{}
		next.SeriesNumber = sql.NullFloat64{}
	}
	if req.SeriesNumber.Set && next.SeriesID.Valid {
		next.SeriesNumber = sql.NullFloat64{Float64: req.SeriesNumber.Value, Valid: req.SeriesNumber.Valid}
	}
	if req.Year.Set && req.Year.Value == 0 {
		next.Year = sql.NullInt64{}
	}
	if removed(req.Publisher) {
		next.Publisher = sql.NullString{}
	}
	if removed(req.Annotation) && b.Annotation.Valid {
		// Empty text, not NULL: NULL means "none found yet", and opening the book
		// or a Deep Index would read the annotation from the file again.
		next.Annotation.String = ""
	}

	return next
}

// removed reports whether a text field was sent, but blank.
func removed(f clearable[string]) bool {
	return f.Set && strings.TrimSpace(f.Value) == ""
}
