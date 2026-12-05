// Package egress serves a single compute node through its private namespace.
package egress

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var special = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("224.0.0.0/4")}

func permitted(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range special {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

var hostName = regexp.MustCompile(`^(?i:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)(?:\.(?i:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?))+$`)
var byteRange = regexp.MustCompile(`^bytes=(?:[0-9]+-[0-9]*|-[0-9]+)(?:, *(?:[0-9]+-[0-9]*|-[0-9]+))*$`)
var entityTags = regexp.MustCompile(`^(?:\*|(?:W/)?"[!#-~]*"(?:, *(?:W/)?"[!#-~]*")*)$`)

func validConditions(h http.Header) bool {
	for _, key := range []string{"Range", "If-Range", "If-None-Match", "If-Match", "If-Modified-Since", "If-Unmodified-Since"} {
		values := h.Values(key)
		if len(values) == 0 {
			continue
		}
		v := values[0]
		if len(values) != 1 || len(v) > 1024 {
			return false
		}
		switch key {
		case "Range":
			if !byteRange.MatchString(v) {
				return false
			}
		case "If-Match", "If-None-Match":
			if !entityTags.MatchString(v) {
				return false
			}
		case "If-Range":
			if strings.HasPrefix(v, "\"") && strings.HasSuffix(v, "\"") && strings.Count(v, "\"") == 2 && entityTags.MatchString(v) {
				continue
			}
			fallthrough
		default:
			if _, err := http.ParseTime(v); err != nil {
				return false
			}
		}
	}
	return true
}
func dial(ctx context.Context, network, addr string) (net.Conn, error) {
	h, p, e := net.SplitHostPort(addr)
	if e != nil || p != "443" || len(h) > 253 || !hostName.MatchString(h) || net.ParseIP(h) != nil {
		return nil, errors.New("HTTPS port 443 required")
	}
	ips, e := net.DefaultResolver.LookupNetIP(ctx, "ip4", h)
	if e != nil {
		return nil, e
	}
	for _, ip := range ips {
		if !permitted(ip) {
			return nil, errors.New("non-public destination")
		}
	}
	if len(ips) == 0 {
		return nil, errors.New("no public IPv4 destination")
	}
	return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp4", net.JoinHostPort(ips[0].String(), p))
}

type TaskLimits struct {
	mu           sync.Mutex
	active       int
	since        time.Time
	requests     int
	nextTransfer [2]time.Time
}

func (l *TaskLimits) enter() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.since) >= time.Second {
		l.since = time.Now()
		l.requests = 0
	}
	if l.active >= 16 || l.requests >= 64 {
		return false
	}
	l.active++
	l.requests++
	return true
}
func (l *TaskLimits) leave() { l.mu.Lock(); l.active--; l.mu.Unlock() }

type Proxy struct {
	Limits          *TaskLimits
	Task, Node, Dir string
	Allowed         map[string]bool
	policy          func() string
	client          *http.Client
	mu              sync.Mutex
	slots           chan struct{}
}

func New(task, node, dir string, allow []string, policy func() string) *Proxy {
	allowed := map[string]bool{}
	for _, s := range allow {
		if h := strings.TrimSpace(strings.ToLower(s)); h != "" {
			allowed[h] = true
		}
	}
	return &Proxy{Limits: &TaskLimits{}, Task: task, Node: node, Dir: dir, Allowed: allowed, policy: policy, slots: make(chan struct{}, 4), client: &http.Client{Timeout: 45 * time.Second, Transport: &http.Transport{DialContext: dial, DisableCompression: true, MaxIdleConnsPerHost: 2, ResponseHeaderTimeout: 8 * time.Second}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	default:
		http.Error(w, "busy", 429)
		return
	}
	if !p.Limits.enter() {
		http.Error(w, "task egress limit reached", 429)
		return
	}
	defer p.Limits.leave()
	policy := p.policy()
	if policy != "pull-only" && policy != "audited" {
		http.Error(w, "network policy denied", 403)
		return
	}
	if len(r.RequestURI) > 2048 {
		http.Error(w, "URL too long", 414)
		return
	}
	if r.Method == "CONNECT" {
		if policy == "pull-only" {
			h, port, err := net.SplitHostPort(r.Host)
			h = strings.ToLower(strings.TrimSpace(h))
			if err != nil || port != "443" || !p.Allowed[h] {
				http.Error(w, "tunnel denied by pull-only policy", 403)
				return
			}
		} else if policy != "audited" {
			http.Error(w, "tunnel denied by network policy", 403)
			return
		}
		p.tunnel(w, r)
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		http.Error(w, "method denied", 403)
		return
	}
	var target *url.URL
	if r.URL.IsAbs() {
		copy := *r.URL
		target = &copy
		if target.Scheme == "http" {
			target.Scheme = "https"
		}
	} else {
		host, path, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if !ok || host == "" {
			http.Error(w, "use /registry.example/path", 400)
			return
		}
		target = &url.URL{Scheme: "https", Host: host, Path: "/" + path, RawQuery: r.URL.RawQuery}
	}
	if target.Scheme != "https" || target.Hostname() == "" || target.User != nil || (target.Port() != "" && target.Port() != "443") {
		http.Error(w, "invalid destination", 403)
		return
	}
	if !validConditions(r.Header) {
		http.Error(w, "invalid conditional request headers", 400)
		return
	}
	host := strings.ToLower(target.Hostname())
	if len(host) > 253 || !hostName.MatchString(host) || net.ParseIP(host) != nil {
		http.Error(w, "DNS hostname required", 403)
		return
	}
	if policy == "pull-only" && !p.Allowed[host] {
		http.Error(w, "registry denied", 403)
		return
	}
	log.Printf("egress task=%s node=%s policy=%s method=%s domain=%q", p.Task, p.Node, policy, r.Method, host)
	digest := sha256.Sum256([]byte("v2 " + target.String()))
	name := filepath.Join(p.Dir, hex.EncodeToString(digest[:]))
	if policy == "pull-only" && !requiresRefresh(r.Header) && serveCached(w, r, name) {
		return
	}
	req, e := http.NewRequestWithContext(r.Context(), r.Method, target.String(), nil)
	if e != nil {
		http.Error(w, "invalid target", 400)
		return
	}
	for _, key := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since"} {
		if value := r.Header.Get(key); value != "" {
			req.Header.Set(key, value)
		}
	}
	res, e := p.client.Do(req)
	if e != nil {
		http.Error(w, "upstream unavailable", 502)
		return
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		http.Error(w, "registry redirect requires an explicit allowlisted URL", 403)
		return
	}
	headers := representationHeaders(res.Header)
	for key, values := range headers {
		w.Header()[key] = values
	}
	if res.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(res.ContentLength, 10))
	}
	w.WriteHeader(res.StatusCode)
	if r.Method == "HEAD" || res.StatusCode == http.StatusNotModified {
		return
	}
	var body io.Reader = res.Body
	var cache *cacheFill
	until, ok := cacheExpiry(res.Header, time.Now())
	if policy == "pull-only" && res.StatusCode == 200 && !ok {
		p.mu.Lock()
		os.Remove(name)
		p.mu.Unlock()
	}
	if policy == "pull-only" && ok && res.StatusCode == 200 && r.Header.Get("Range") == "" && !requestNoStore(r.Header) && res.ContentLength <= maxEntry {
		cache = beginCache(p.Dir, headers, until)
		if cache != nil {
			defer cache.discard()
			body = io.TeeReader(res.Body, cache)
		}
	}
	written, err := io.Copy(w, body)
	if err != nil || (res.ContentLength >= 0 && written != res.ContentLength) {
		panic(http.ErrAbortHandler)
	}
	if cache != nil {
		cache.publish(p, name)
	}
}

func (p *Proxy) trim(limit int64) error {
	entries, e := os.ReadDir(p.Dir)
	if e != nil {
		return e
	}
	var files []os.FileInfo
	var total int64
	for _, entry := range entries {
		if len(entry.Name()) != 64 {
			continue
		}
		st, e := entry.Info()
		if e != nil {
			return e
		}
		files = append(files, st)
		total += st.Size()
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ModTime().Before(files[j].ModTime()) })
	for i, f := range files {
		if len(files)-i < 4096 && total <= limit && time.Since(f.ModTime()) < time.Hour {
			break
		}
		if e := os.Remove(filepath.Join(p.Dir, f.Name())); e != nil {
			return e
		}
		total -= f.Size()
	}
	return nil
}

// Share a 16 Mbit/s budget per direction across this task's CONNECT streams.
func (l *TaskLimits) transfer(dst io.Writer, src io.Reader, direction int) {
	const bytesPerSecond = 2_000_000
	var buf [16 << 10]byte
	for {
		n, err := src.Read(buf[:])
		if n > 0 {
			l.mu.Lock()
			at := l.nextTransfer[direction]
			if now := time.Now(); at.Before(now) {
				at = now
			}
			l.nextTransfer[direction] = at.Add(time.Duration(n) * time.Second / bytesPerSecond)
			l.mu.Unlock()
			time.Sleep(time.Until(at))
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
func (p *Proxy) tunnel(w http.ResponseWriter, r *http.Request) {
	h, port, e := net.SplitHostPort(r.Host)
	if e != nil || port != "443" {
		http.Error(w, "HTTPS port 443 required", 403)
		return
	}
	peer, e := dial(r.Context(), "tcp", r.Host)
	if e != nil {
		http.Error(w, "destination denied", 403)
		return
	}
	defer peer.Close()
	hijack, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "tunnel unavailable", 503)
		return
	}
	client, buf, e := hijack.Hijack()
	if e != nil {
		return
	}
	defer client.Close()
	log.Printf("egress task=%s node=%s policy=audited domain=%q", p.Task, p.Node, h)
	deadline := time.Now().Add(2 * time.Minute)
	peer.SetDeadline(deadline)
	client.SetDeadline(deadline)
	fmt.Fprint(buf, "HTTP/1.1 200 Connection Established\r\n\r\n")
	if buf.Flush() != nil {
		return
	}
	done := make(chan struct{})
	go func() { defer close(done); p.Limits.transfer(peer, buf, 0); peer.Close() }()
	p.Limits.transfer(client, peer, 1)
	client.Close()
	<-done
}
