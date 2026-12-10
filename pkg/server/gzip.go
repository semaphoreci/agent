package server

import (
	"compress/gzip"
	"net/http"

	"github.com/semaphoreci/agent/pkg/httputils"
	log "github.com/sirupsen/logrus"
)

// gzipResponse compresses the response when the client accepts gzip.
// Only gzip is offered: every client that asks for compression decodes it.
func gzipResponse(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		if !httputils.AcceptsGzip(r.Header) {
			next(w, r)
			return
		}

		w.Header().Set("Content-Encoding", "gzip")

		// BestSpeed is a valid level, so this never fails.
		writer, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		defer func() {
			if err := writer.Close(); err != nil {
				log.Errorf("Error finishing compressed response: %v", err)
			}
		}()

		next(&gzipResponseWriter{ResponseWriter: w, writer: writer}, r)
	}
}

type gzipResponseWriter struct {
	http.ResponseWriter
	writer *gzip.Writer
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	// A length set for the uncompressed body would be wrong.
	w.Header().Del("Content-Length")
	w.ResponseWriter.WriteHeader(code)
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	return w.writer.Write(b)
}
