package kvstore

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// Handler serves the store over HTTP:
//
//	GET    /keys/{key}   200 + the value, or 404
//	PUT    /keys/{key}   body = the value; 204
//	DELETE /keys/{key}   204, or 404
//	GET    /stats        JSON Stats
//	POST   /compact      204
//
// Keys may contain slashes ({key...} matches the rest of the path) and
// any byte, percent-encoded.
//
// Handlers call the store directly, although Set may block for a whole
// fsync. Each request runs on its own goroutine, and a goroutine blocked
// in a system call doesn't hold up the others: the runtime hands its P
// (scheduler slot) to another thread. Rust's kvs (8d) had to move every
// engine call to spawn_blocking for the same effect.
func Handler(s *Store) http.Handler {
	mux := http.NewServeMux() // Go 1.22 patterns: method, path, wildcards
	mux.HandleFunc("GET /keys/{key...}", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.Get([]byte(r.PathValue("key")))
		if err != nil {
			httpError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(v)
	})
	mux.HandleFunc("PUT /keys/{key...}", func(w http.ResponseWriter, r *http.Request) {
		// Never trust a client's length: MaxBytesReader stops reading (and
		// fails the request) past the limit, whatever Content-Length says.
		value, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxValueLen))
		if err != nil {
			httpError(w, err)
			return
		}
		if err := s.Set([]byte(r.PathValue("key")), value); err != nil {
			httpError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /keys/{key...}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Remove([]byte(r.PathValue("key"))); err != nil {
			httpError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.Stats())
	})
	mux.HandleFunc("POST /compact", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Compact(); err != nil {
			httpError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

// httpError maps store errors to status codes.
func httpError(w http.ResponseWriter, err error) {
	var tooBig *http.MaxBytesError
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, ErrKeyTooLarge), errors.Is(err, ErrValueTooLarge), errors.As(err, &tooBig):
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.Is(err, ErrClosed):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
