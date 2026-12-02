package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
)

const (
	maxQueryBodyBytes   = 4096
	maxDNSWireNameBytes = 255
)

func limitQueryBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/query" {
			next.ServeHTTP(w, r)

			return
		}
		if r.ContentLength > maxQueryBodyBytes {
			http.Error(w, "query body exceeds 4096 bytes", http.StatusRequestEntityTooLarge)

			return
		}
		defer r.Body.Close()
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxQueryBodyBytes))
		if err != nil {
			status := http.StatusBadRequest
			if _, oversized := errors.AsType[*http.MaxBytesError](err); oversized {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, "can't read query body", status)

			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}
