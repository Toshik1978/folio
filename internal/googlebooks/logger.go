package googlebooks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

const (
	bold         = "\x1b[1m"
	reset        = "\x1b[0m"
	colorGreen   = "\x1b[32m"
	colorMagenta = "\x1b[35m"
	colorCyan    = "\x1b[36m"
)

// Both request log lines open with "google books" so they read distinctly from
// Folio's inbound request logs: these are the client's own upstream round trips.
const (
	// logHead renders "google books METHOD URL" — method in bold magenta, URL in
	// cyan. Shared by the success and failure lines.
	logHead = "google books " +
		bold + colorMagenta + "%s" + reset + " " +
		colorCyan + "%s" + reset

	// logTail closes a line with the round-trip duration in green.
	logTail = " in " + colorGreen + "%v" + reset

	// successFormat slots the HTTP status (bold green) between head and tail.
	successFormat = logHead + " - " + bold + colorGreen + "%d" + reset + logTail

	// failureFormat mirrors successFormat without the status (there is no
	// response); the error itself rides along as a slog "error" attribute.
	failureFormat = logHead + logTail
)

// loggingTransport is a custom http.RoundTripper for proper logging.
type loggingTransport struct {
	log        *slog.Logger
	underlying http.RoundTripper
}

func newLoggingTransport(log *slog.Logger, underlying http.RoundTripper) http.RoundTripper {
	if underlying == nil {
		underlying = http.DefaultTransport
	}
	return &loggingTransport{log: log, underlying: underlying}
}

func (t *loggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.underlying.RoundTrip(req)
	duration := time.Since(start)

	// gosec G706 flags the request's method and URL in these log messages as
	// log injection. Not reachable here: the request is this client's own
	// outbound call, built by http.NewRequestWithContext, whose url.Parse rejects
	// control characters (so no CR/LF can forge a log line), and whose method is
	// a constant.
	if err != nil {
		msg := fmt.Sprintf(failureFormat, req.Method, req.URL.String(), duration)
		// A cancelled or timed-out round trip is expected, not a fault: the
		// metadata/cover aggregator wraps each source in its own per-source
		// deadline and cancels the losers, so logging those at Error would flood
		// the logs with spurious noise. Genuine transport failures log at Warn: a
		// missed online lookup is best-effort and must not count as an error.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			t.log.Debug(msg, "error", err) //nolint:gosec // G706: see above
		} else {
			t.log.Warn(msg, "error", err) //nolint:gosec // G706: see above
		}

		return nil, fmt.Errorf("google books failed: %w", err)
	}

	msg := fmt.Sprintf(successFormat, req.Method, req.URL.String(), resp.StatusCode, duration)
	t.log.Debug(msg) //nolint:gosec // G706: see above

	return resp, nil
}
