package egress

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
)

func TestPullRejectsBeforeNetwork(t *testing.T) {
	p := New("t", "n", t.TempDir(), []string{"registry.example"}, func() string { return "pull-only" })
	for _, v := range []struct{ method, url string }{{"POST", "http://registry.example/pkg"}, {"GET", "http://unlisted.example/out"}, {"CONNECT", "https://registry.example:443"}} {
		r := httptest.NewRequest(v.method, v.url, nil)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatal(v, w.Code)
		}
	}
	for _, s := range []string{"127.0.0.1", "::ffff:127.0.0.1", "100.64.0.1", "169.254.169.254", "192.168.0.2", "10.1.2.3", "224.0.0.2"} {
		if permitted(netip.MustParseAddr(s)) {
			t.Fatal(s)
		}
	}
}

type localProvider func(*http.Request) (*http.Response, error)

func (f localProvider) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPackageCachePreservesHTTPAndStreamsWithoutDisk(t *testing.T) {
	dir := t.TempDir()
	p := New("t", "n", dir, []string{"packages.example"}, func() string { return "pull-only" })
	payload := "0123456789"
	calls := 0
	p.client.Transport = localProvider(func(r *http.Request) (*http.Response, error) {
		calls++
		h := http.Header{}
		h.Set("ETag", `"v1"`)
		h.Set("Content-Type", "application/x-package")
		h.Set("Cache-Control", "public, max-age=60")
		if r.URL.Path == "/private" {
			h.Set("Cache-Control", "private")
		}
		return &http.Response{StatusCode: 200, Header: h, ContentLength: int64(len(payload)), Body: io.NopCloser(strings.NewReader(payload))}, nil
	})
	run := func(method, path string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://packages.example/"+path, nil)
		for key, value := range headers {
			r.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w
	}
	if first := run("GET", "normal", nil); first.Body.String() != payload {
		t.Fatal(first.Body.String())
	}
	head := run("HEAD", "normal", nil)
	if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") != "10" || head.Header().Get("Content-Type") != "application/x-package" {
		t.Fatal(head)
	}
	part := run("GET", "normal", map[string]string{"Range": "bytes=2-5"})
	if part.Code != 206 || part.Body.String() != "2345" || part.Header().Get("Content-Range") != "bytes 2-5/10" {
		t.Fatal(part)
	}
	check := run("GET", "normal", map[string]string{"If-None-Match": `"v1"`})
	if check.Code != 304 || check.Body.Len() != 0 || calls != 1 {
		t.Fatal(check, calls)
	}
	for range 2 {
		run("GET", "private", nil)
	}
	if calls != 3 {
		t.Fatal("private response reused")
	}
	p.Dir = filepath.Join(dir, "missing")
	if miss := run("GET", "other", nil); miss.Code != 200 || miss.Body.String() != payload {
		t.Fatal("cache allocation interrupted download", miss)
	}
	t.Log("one upstream fetch served GET, HEAD, byte range, and conditional request; private and unavailable-cache downloads passed")
}
