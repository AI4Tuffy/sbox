package egress

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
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
