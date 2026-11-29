package server

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"

	"github.com/skobkin/magnetico-web/internal/ingest/crawlerauth"
	ingesttelemetry "github.com/skobkin/magnetico-web/internal/ingest/telemetry"
	"github.com/skobkin/magnetico-web/internal/telemetry"
)

// DefaultTelemetrySlots bounds concurrent telemetry handlers. The slot is
// taken before authentication, so telemetry holds at most this many of the
// shared authenticator's query slots, pending digests and waiters
// (crawler-telemetry-v1 §3.3).
const DefaultTelemetrySlots = 2

// TelemetryStore is the telemetry seam (*ingesttelemetry.Store).
type TelemetryStore interface {
	Submit(ctx context.Context, crawlerID string, r *telemetry.Report) (ingesttelemetry.Result, error)
}

// TelemetryLimiter is the in-process per-crawler rate limit
// (*ingesttelemetry.Limiter).
type TelemetryLimiter interface {
	Allow(crawlerID string) (bool, int)
}

func writeTelemetryRetry(w http.ResponseWriter, status int, code string, seconds int) {
	w.Header().Set("Retry-After", strconv.Itoa(max(seconds, 1)))
	writeError(w, status, code, true)
}

// handleTelemetry is POST /api/ingest/v1/telemetry (crawler-telemetry-v1 §3).
// Order: method → telemetry slot → authentication → per-crawler rate limit
// → content type → body. The body is not read before authentication, and
// identity comes only from the credential. Telemetry requests change only
// the authenticator's counters, never the other ingest statistics (U12).
func (s *Server) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", false)
		return
	}
	if !acquire(s.telemetry) {
		writeTelemetryRetry(w, http.StatusServiceUnavailable, "busy", ingesttelemetry.RetryTransient)
		return
	}
	defer func() { <-s.telemetry }()

	id, err := s.cfg.Auth.Authenticate(r.Context(), bearerToken(r))
	switch {
	case err == nil:
	case errors.Is(err, crawlerauth.ErrUnauthorized):
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "unauthorized", false)
		return
	case r.Context().Err() != nil:
		return
	default:
		var un crawlerauth.ErrUnavailable
		if errors.As(err, &un) && un.Busy {
			writeTelemetryRetry(w, http.StatusServiceUnavailable, "busy", ingesttelemetry.RetryTransient)
		} else {
			writeTelemetryRetry(w, http.StatusServiceUnavailable, "storage_unavailable", ingesttelemetry.RetryTransient)
		}
		return
	}
	if s.cfg.TelemetryLimiter != nil {
		if ok, wait := s.cfg.TelemetryLimiter.Allow(id.CrawlerID); !ok {
			writeTelemetryRetry(w, http.StatusTooManyRequests, "rate_limited", wait)
			return
		}
	}
	if s.cfg.Telemetry == nil {
		// The statistics kill switch: telemetry is disabled with them (U14).
		writeTelemetryRetry(w, http.StatusServiceUnavailable, "telemetry_unavailable", ingesttelemetry.RetryConfigured)
		return
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", false)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, telemetry.MaxBodyBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", false)
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request", false)
		return
	}
	rep, err := telemetry.Decode(body)
	if err == nil {
		err = rep.Validate()
	}
	switch {
	case errors.Is(err, telemetry.ErrUnsupportedVersion):
		writeError(w, http.StatusBadRequest, "unsupported_version", false)
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, "invalid_report", false)
		return
	}
	res, err := s.cfg.Telemetry.Submit(r.Context(), id.CrawlerID, rep)
	var rl *ingesttelemetry.RateLimitedError
	var un *ingesttelemetry.UnavailableError
	switch {
	case err == nil:
		writeJSON(w, http.StatusAccepted, map[string]string{"result": string(res)})
	case errors.As(err, &rl):
		writeTelemetryRetry(w, http.StatusTooManyRequests, "rate_limited", rl.RetryAfter)
	case errors.As(err, &un):
		writeTelemetryRetry(w, http.StatusServiceUnavailable, "telemetry_unavailable", un.RetryAfter)
	case r.Context().Err() != nil:
		return
	default:
		writeTelemetryRetry(w, http.StatusServiceUnavailable, "storage_unavailable", ingesttelemetry.RetryTransient)
	}
}
