package kvstore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func do(t *testing.T, method, url string, body []byte) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func newServer(t *testing.T) (*Store, *httptest.Server) {
	t.Helper()
	s := openWith(t, t.TempDir(), manual)
	srv := httptest.NewServer(Handler(s)) // a real server on 127.0.0.1:random
	t.Cleanup(srv.Close)
	return s, srv
}

func TestHTTPAPI(t *testing.T) {
	_, srv := newServer(t)
	keyURL := srv.URL + "/keys/" + url.PathEscape("dir/with spaces") // slashes and spaces in keys
	if code, _ := do(t, "GET", keyURL, nil); code != 404 {
		t.Fatalf("missing key: %d", code)
	}
	if code, _ := do(t, "PUT", keyURL, []byte("v\x00binary")); code != 204 {
		t.Fatalf("PUT: %d", code)
	}
	if code, body := do(t, "GET", keyURL, nil); code != 200 || string(body) != "v\x00binary" {
		t.Fatalf("GET: %d %q", code, body)
	}
	if code, _ := do(t, "DELETE", keyURL, nil); code != 204 {
		t.Fatalf("DELETE: %d", code)
	}
	if code, _ := do(t, "DELETE", keyURL, nil); code != 404 {
		t.Fatalf("second DELETE: %d", code)
	}
	if code, _ := do(t, "POST", srv.URL+"/keys/x", nil); code != 405 {
		t.Fatalf("POST to a key: %d, want 405 Method Not Allowed", code)
	}
	if code, _ := do(t, "POST", srv.URL+"/compact", nil); code != 204 {
		t.Fatalf("compact: %d", code)
	}
	code, body := do(t, "GET", srv.URL+"/stats", nil)
	var st Stats
	if code != 200 || json.Unmarshal(body, &st) != nil || st.Keys != 0 || st.Segments != 2 {
		t.Fatalf("stats: %d %s", code, body)
	}
}

func TestHTTPLimits(t *testing.T) {
	_, srv := newServer(t)
	if code, _ := do(t, "PUT", srv.URL+"/keys/big", make([]byte, MaxValueLen+1)); code != 413 {
		t.Fatalf("oversized value: %d, want 413", code)
	}
	if code, _ := do(t, "PUT", srv.URL+"/keys/"+strings.Repeat("k", MaxKeyLen+1), []byte("v")); code != 413 && code != 431 {
		t.Fatalf("oversized key: %d", code) // 431 if the URL is too long for net/http itself
	}
}

func TestHTTPConcurrentClients(t *testing.T) {
	s, srv := newServer(t)
	var wg sync.WaitGroup
	for c := range 16 {
		wg.Go(func() {
			for i := range 50 {
				u := fmt.Sprintf("%s/keys/c%d-k%d", srv.URL, c, i)
				req, _ := http.NewRequest("PUT", u, strings.NewReader(fmt.Sprint(i)))
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
			}
		})
	}
	wg.Wait()
	if n := s.Stats().Keys; n != 16*50 {
		t.Fatalf("%d keys", n)
	}
}
