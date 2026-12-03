package egress

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const maxEntry = 32 << 20

type cacheMeta struct {
	Headers http.Header
	Expires time.Time
	Stored  time.Time
}

func representationHeaders(src http.Header) http.Header {
	out := make(http.Header)
	for _, key := range []string{"Content-Type", "Content-Encoding", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified", "Cache-Control", "Expires", "Vary", "Age"} {
		if values := src.Values(key); len(values) > 0 {
			out[http.CanonicalHeaderKey(key)] = values
		}
	}
	return out
}

func directives(h http.Header) []string {
	return strings.Split(strings.ToLower(strings.Join(h.Values("Cache-Control"), ",")), ",")
}
func requestNoStore(h http.Header) bool {
	for _, d := range directives(h) {
		if strings.TrimSpace(d) == "no-store" {
			return true
		}
	}
	return false
}
func requiresRefresh(h http.Header) bool {
	for _, d := range directives(h) {
		switch strings.TrimSpace(d) {
		case "no-store", "no-cache", "max-age=0":
			return true
		}
	}
	return strings.EqualFold(h.Get("Pragma"), "no-cache")
}
func cacheExpiry(h http.Header, now time.Time) (time.Time, bool) {
	ttl := time.Hour
	if len(h.Values("Set-Cookie")) > 0 || h.Get("Vary") != "" {
		return now, false
	}
	if value := h.Get("Expires"); value != "" {
		exp, err := http.ParseTime(value)
		if err != nil {
			return now, false
		}
		ttl = min(ttl, exp.Sub(now))
	}
	for _, directive := range directives(h) {
		key, value, _ := strings.Cut(strings.TrimSpace(directive), "=")
		switch key {
		case "no-store", "no-cache", "private":
			return now, false
		case "max-age", "s-maxage":
			n, err := strconv.ParseUint(strings.Trim(value, "\""), 10, 32)
			if err != nil {
				return now, false
			}
			ttl = min(ttl, time.Duration(n)*time.Second)
		}
	}
	if age := h.Get("Age"); age != "" {
		n, err := strconv.ParseUint(age, 10, 32)
		if err != nil {
			return now, false
		}
		ttl -= time.Duration(n) * time.Second
	}
	return now.Add(ttl), ttl > 0
}

func serveCached(w http.ResponseWriter, r *http.Request, name string) bool {
	f, err := os.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	reader := bufio.NewReaderSize(f, 16<<10)
	header, err := reader.ReadSlice('\n')
	var m cacheMeta
	if err != nil || json.Unmarshal(header, &m) != nil || !time.Now().Before(m.Expires) {
		return false
	}
	for key, value := range m.Headers {
		w.Header()[key] = value
	}
	age, _ := strconv.ParseInt(m.Headers.Get("Age"), 10, 64)
	w.Header().Set("Age", strconv.FormatInt(age+int64(time.Since(m.Stored)/time.Second), 10))
	modified, _ := http.ParseTime(m.Headers.Get("Last-Modified"))
	size := info.Size() - int64(len(header))
	http.ServeContent(w, r, r.URL.Path, modified, io.NewSectionReader(f, int64(len(header)), size))
	return true
}

// A failed optional disk write must not truncate the package sent to a client.
type cacheFill struct {
	file  *os.File
	path  string
	bytes int64
}

func beginCache(dir string, h http.Header, expiry time.Time) *cacheFill {
	header, err := json.Marshal(cacheMeta{Headers: h, Expires: expiry, Stored: time.Now()})
	if err != nil || len(header)+1 >= 16<<10 {
		return nil
	}
	f, err := os.CreateTemp(dir, "partial-")
	if err != nil {
		return nil
	}
	c := &cacheFill{file: f, path: f.Name()}
	if _, err = f.Write(append(header, '\n')); err != nil {
		c.discard()
		return nil
	}
	return c
}
func (c *cacheFill) discard() {
	if c.file != nil {
		c.file.Close()
		c.file = nil
	}
	if c.path != "" {
		os.Remove(c.path)
		c.path = ""
	}
}
func (c *cacheFill) Write(b []byte) (int, error) {
	if c.file != nil {
		c.bytes += int64(len(b))
		if c.bytes > maxEntry {
			c.discard()
		} else if _, err := c.file.Write(b); err != nil {
			c.discard()
		}
	}
	return len(b), nil
}
func (c *cacheFill) publish(p *Proxy, name string) {
	if c.file == nil {
		return
	}
	st, err := c.file.Stat()
	err = errors.Join(err, c.file.Close())
	c.file = nil
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err = p.trim((128 << 20) - st.Size()); err != nil {
		log.Printf("egress cache trim: %v", err)
		return
	}
	if err = os.Rename(c.path, name); err != nil {
		log.Printf("egress cache commit: %v", err)
		return
	}
	c.path = ""
}
