package control

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	rt "sbox/internal/runtime"
	"sbox/internal/state"
)

func jsonOut(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, e error) {
	status := 500
	switch {
	case errors.Is(e, sql.ErrNoRows), errors.Is(e, fs.ErrNotExist):
		status = 404
	case errors.Is(e, state.ErrBudget):
		status = 429
	case errors.Is(e, errInvalid):
		status = 400
	case errors.Is(e, errConflict), errors.Is(e, fs.ErrExist):
		status = 409
	case errors.Is(e, rt.ErrUnavailable):
		status = 503
	case errors.Is(e, context.DeadlineExceeded):
		status = 504
	}
	jsonOut(w, status, map[string]string{"error": e.Error()})
}
func body(w http.ResponseWriter, r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	dec.DisallowUnknownFields()
	if e := dec.Decode(dst); e != nil {
		return invalid(e.Error())
	}
	var extra any
	if e := dec.Decode(&extra); e != io.EOF {
		return invalid("expected one JSON document")
	}
	return nil
}
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, e := url.Parse(origin)
	return e == nil && u.Host == r.Host && ((u.Scheme == "http" && r.TLS == nil) || (u.Scheme == "https" && r.TLS != nil))
}
type loginGuard struct {
	mu      sync.Mutex
	buckets map[string][]time.Time
}

func newLoginGuard() *loginGuard {
	return &loginGuard{buckets: map[string][]time.Time{}}
}

func (g *loginGuard) allow(ip string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	list := g.buckets[ip]
	kept := list[:0]
	for _, ts := range list {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(g.buckets, ip)
		return true
	}
	g.buckets[ip] = kept
	return len(kept) < 10
}

func (g *loginGuard) fail(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	list := g.buckets[ip]
	kept := list[:0]
	for _, ts := range list {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	g.buckets[ip] = append(kept, now)
}

func (g *loginGuard) clear(ip string) {
	g.mu.Lock()
	delete(g.buckets, ip)
	g.mu.Unlock()
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (c *Core) cookie(expires string) string {
	mac := hmac.New(sha256.New, []byte(c.Token))
	mac.Write([]byte("session/" + expires))
	return expires + "." + hex.EncodeToString(mac.Sum(nil))
}
func (c *Core) browserCookie(r *http.Request) (string, int64, bool) {
	ck, err := r.Cookie("sbox_session")
	if err != nil {
		return "", 0, false
	}
	pos := strings.LastIndexByte(ck.Value, '.')
	if pos <= 0 {
		return "", 0, false
	}
	signed := ck.Value[:pos]
	stamp, _, _ := strings.Cut(signed, ".")
	expiry, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || expiry <= time.Now().Unix() || !equal(c.cookie(signed), ck.Value) {
		return "", 0, false
	}
	return ck.Value, expiry, true
}
func (c *Core) HTTP(assets fs.FS) http.Handler {
	mux := http.NewServeMux()
	c.modelRoutes(mux)
	mux.HandleFunc("GET /api/v1/settings", c.settings)
	mux.HandleFunc("PATCH /api/v1/settings", c.settings)
	mux.HandleFunc("GET /api/v1/events/global", c.globalEvents)
	guard := newLoginGuard()
	mux.HandleFunc("POST /api/v1/login", func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)
		if !guard.allow(ip) {
			jsonOut(w, 429, map[string]string{"error": "登录尝试过于频繁，请一分钟后重试"})
			return
		}
		var in struct {
			Password string `json:"password"`
			Token    string `json:"token"`
		}
		if e := body(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		secret := in.Password
		if secret == "" {
			secret = in.Token
		}
		if !equal(secret, c.Token) {
			guard.fail(ip)
			jsonOut(w, 401, map[string]string{"error": "密码错误，请重试"})
			return
		}
		guard.clear(ip)
		expiry := time.Now().Add(12 * time.Hour)
		http.SetCookie(w, &http.Cookie{Name: "sbox_session", Value: c.cookie(strconv.FormatInt(expiry.Unix(), 10) + "." + state.ID()), Path: "/api/v1", HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil, Expires: expiry})
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /api/v1/logout", func(w http.ResponseWriter, r *http.Request) {
		if cookie, expiry, ok := c.browserCookie(r); ok {
			if err := c.Store.RevokeSession(cookie, expiry); err != nil {
				fail(w, err)
				return
			}
		}
		http.SetCookie(w, &http.Cookie{Name: "sbox_session", Path: "/api/v1", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
		w.WriteHeader(204)
	})
	usdBudgets := func() string {
		if c.priced("") {
			return "configured"
		}
		return "unpriced"
	}
	mux.HandleFunc("GET /api/v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
		capabilities := c.Runtime.Capabilities()
		capabilities["usd_budget"] = usdBudgets()
		capabilities["model"] = c.Proxy.Tariff.Model
		capabilities["master_model"] = c.Proxy.Tariff.Model
		if c.Registry != nil {
			capabilities["model"] = c.Registry.Table().Default(false)
			capabilities["master_model"] = c.Registry.Table().Default(true)
		}
		jsonOut(w, 200, capabilities)
	})
	mux.HandleFunc("GET /api/v1/workbench", func(w http.ResponseWriter, r *http.Request) {
		v, e := c.Store.WorkbenchIndex()
		if e != nil {
			fail(w, e)
			return
		}
		profiles := []string{}
		for _, kv := range os.Environ() {
			k, v, _ := strings.Cut(kv, "=")
			if name, ok := strings.CutPrefix(k, "SBOX_L3_PROFILE_"); ok && name != "" && filepath.IsAbs(v) {
				profiles = append(profiles, name)
			}
		}
		slices.Sort(profiles)
		v["kernel_profiles"] = profiles
		mesh := []string{}
		for i := 0; i < 64; i++ {
			mesh = append(mesh, rt.MeshAddress(i+2))
		}
		v["mesh_ips"] = mesh
		jsonOut(w, 200, v)
	})
	mux.HandleFunc("GET /api/v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		payload, e := c.Store.TaskIndexJSON()
		if e != nil {
			fail(w, e)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Sbox-USD-Budget", usdBudgets())
		w.Write(payload)
	})
	mux.HandleFunc("POST /api/v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		var in createInput
		if e := body(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		t, e := c.create(in)
		if e != nil {
			fail(w, e)
			return
		}
		jsonOut(w, 201, t)
	})
	mux.HandleFunc("/api/v1/tasks/{id}", c.task)
	mux.HandleFunc("GET /api/v1/tasks/{id}/logs/{exec}/stream", c.liveLog)
	mux.HandleFunc("/api/v1/tasks/{id}/{rest...}", c.task)
	mux.Handle("/", http.FileServerFS(assets))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'; font-src 'self'; img-src 'self' data:; object-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
			if !sameOrigin(r) {
				jsonOut(w, 403, map[string]string{"error": "origin rejected"})
				return
			}
			token, hasBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			bearer := hasBearer && equal(token, c.Token)
			if r.URL.Path != "/api/v1/login" && !bearer {
				cookie, expiry, ok := c.browserCookie(r)
				if !ok || c.Store.SessionRevoked(cookie) {
					jsonOut(w, 401, map[string]string{"error": "请先登录工作台"})
					return
				}
				if websocket.IsWebSocketUpgrade(r) {
					revoked, unwatch, valid := c.Store.WatchSession(cookie)
					if !valid {
						jsonOut(w, 401, map[string]string{"error": "session expired"})
						return
					}
					defer unwatch()
					life, end := context.WithDeadline(r.Context(), time.Unix(expiry, 0))
					defer end()
					go func() {
						select {
						case <-revoked:
							end()
						case <-life.Done():
						}
					}()
					r = r.WithContext(life)
				}
			}
		}
		mux.ServeHTTP(w, r)
	})
}
func (c *Core) local(id string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handled, err := c.workerOperation(w, r, id, strings.TrimPrefix(r.URL.Path, "/"), true); handled {
			if err != nil {
				fail(w, err)
			}
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /status":
			t, e := c.Store.Get(id)
			if e != nil {
				fail(w, e)
				return
			}
			addrs := map[string]string{}
			if t.Network == "lab-mesh" {
				for i, n := range t.Nodes {
					addrs[n.Name] = rt.MeshAddress(i + 2)
				}
			}
			jsonOut(w, 200, struct {
				state.Task
				Mesh map[string]string `json:"mesh_ipv4,omitempty"`
			}{t, addrs})
		case "POST /exec":
			var in struct {
				Node    string
				Argv    []string
				Timeout int64 `json:"timeout_ms"`
			}
			if e := body(w, r, &in); e != nil {
				fail(w, e)
				return
			}
			if in.Timeout < 0 || in.Timeout > 86400000 || len(in.Argv) == 0 {
				fail(w, invalid("invalid command or timeout"))
				return
			}
			v, e := c.exec(r.Context(), id, in.Node, in.Argv, time.Duration(in.Timeout)*time.Millisecond)
			if e != nil {
				fail(w, e)
				return
			}
			jsonOut(w, 200, v)
		default:
			jsonOut(w, 404, map[string]string{"error": "unknown task socket operation"})
		}
	})
}
func (c *Core) task(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rest := r.PathValue("rest")
	if r.Method == "DELETE" && rest == "" {
		if err := c.deleteTask(r.Context(), id); err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(204)
		return
	}
	if removing, err := c.Store.Deleting(id); err != nil || removing {
		if err == nil {
			err = conflict("task deletion in progress")
		}
		fail(w, err)
		return
	}
	if r.Method == http.MethodGet && rest == "" {
		doc, err := c.Store.TaskJSON(id)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(doc)
		return
	}
	t, e := c.Store.Get(id)
	if e != nil {
		fail(w, e)
		return
	}
	if handled, err := c.workerOperation(w, r, id, rest, false); handled {
		if err != nil {
			fail(w, err)
		}
		return
	}
	switch r.Method + " " + rest {
	case "PATCH ":
		e = c.patch(w, r, t)
		if e == nil {
			t, e = c.Store.Get(id)
			if e == nil {
				jsonOut(w, 200, t)
				return
			}
		}
	case "POST prompt", "POST steer", "POST follow-up":
		var in struct {
			Text        string
			Attachments []string `json:"attachment_ids"`
		}
		if e = body(w, r, &in); e == nil {
			trimmed := strings.TrimSpace(in.Text)
			if rest == "prompt" && len(in.Attachments) == 0 && (trimmed == "/compact" || strings.HasPrefix(trimmed, "/compact ")) {
				instr := strings.TrimSpace(strings.TrimPrefix(trimmed, "/compact"))
				res, err := c.compact(r.Context(), id, instr)
				if err != nil {
					fail(w, err)
					return
				}
				jsonOut(w, 200, res)
				return
			}
			var queued bool
			queued, e = c.dispatch(r.Context(), id, rest, in.Text, in.Attachments)
			if queued && e == nil {
				jsonOut(w, 202, map[string]string{"state": "QUEUED"})
				return
			}
		}
	case "POST interrupt-prompt":
		var in struct {
			Text        string
			Attachments []string `json:"attachment_ids"`
		}
		if e = body(w, r, &in); e == nil {
			var queued bool
			queued, e = c.interruptAndPrompt(r.Context(), id, in.Text, in.Attachments)
			if queued && e == nil {
				jsonOut(w, 202, map[string]string{"state": "QUEUED"})
				return
			}
		}
	case "POST compact":
		var in struct {
			Instructions string `json:"instructions"`
		}
		if r.ContentLength != 0 {
			if e = body(w, r, &in); e != nil {
				break
			}
		}
		res, err := c.compact(r.Context(), id, in.Instructions)
		if err != nil {
			fail(w, err)
			return
		}
		jsonOut(w, 200, res)
		return
	case "POST release":
		b := c.box(id)
		b.op.Lock()
		defer b.op.Unlock()
		b.mu.Lock()
		active := b.running || b.stopping != nil || len(b.jobs) > 0 || b.checkpointing
		b.mu.Unlock()
		if active {
			e = conflict("interrupt active work before releasing resources")
		} else {
			e = c.release(id, b, true)
		}
	case "POST interrupt":
		ctx, end := context.WithTimeout(c.ctx, 15*time.Second)
		defer end()
		e = c.interrupt(ctx, id, false)
	case "GET session-tree":
		offset, err := integer(r, "offset", 0, 0, 1<<62)
		if err != nil {
			fail(w, err)
			return
		}
		workspace := c.workspace(id)
		unlock, err := c.readWorkspace(id, workspace)
		if err != nil {
			fail(w, err)
			return
		}
		page, err := paginateTimeline(filepath.Join(filepath.Dir(workspace), "agent-sessions"), r.URL.Query().Get("file"), offset)
		unlock()
		if err != nil {
			fail(w, err)
			return
		}
		jsonOut(w, 200, page)
		return
	case "GET sessions":
		dir := filepath.Join(filepath.Dir(c.workspace(id)), "agent-sessions")
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			fail(w, err)
			return
		}
		names := []string{}
		for _, entry := range entries {
			if _, ok := checkpointSessionName(sessionPrefix + entry.Name()); ok && entry.Type().IsRegular() {
				names = append(names, entry.Name())
			}
		}
		jsonOut(w, http.StatusOK, names)
		return
	case "GET snapshots":
		ss, err := c.Store.Snapshots(id)
		if err != nil {
			fail(w, err)
			return
		}
		jsonOut(w, 200, ss)
		return
	case "POST snapshots":
		var in struct{ Tag string }
		if e = body(w, r, &in); e == nil {
			snapshotID := state.ID()
			e = c.checkpoint(r.Context(), id, in.Tag, snapshotID, true)
			if e == nil {
				jsonOut(w, http.StatusCreated, map[string]string{"snapshot_id": snapshotID})
				return
			}
		}
	case "GET events", "GET stream":
		if rest == "stream" {
			after, err := integer(r, "since_seq", 0, 0, 1<<62)
			if err != nil {
				fail(w, err)
				return
			}
			c.stream(w, r, id, after)
			return
		}
		q := r.URL.Query()
		if q.Get("tail") == "1" || q.Get("before_seq") != "" {
			before, err := integer(r, "before_seq", 0, 0, 1<<62)
			if err != nil {
				fail(w, err)
				return
			}
			limit, err := integer(r, "limit", 200, 1, 512)
			if err != nil {
				fail(w, err)
				return
			}
			events, more, err := c.Store.EventPageBefore(id, before, int(limit))
			if err != nil {
				fail(w, err)
				return
			}
			w.Header().Set("X-Sbox-Has-More", strconv.FormatBool(more))
			oldest, latest := int64(0), int64(0)
			if len(events) > 0 {
				oldest = events[0].Seq
				latest = events[len(events)-1].Seq
			}
			w.Header().Set("X-Sbox-Oldest-Seq", strconv.FormatInt(oldest, 10))
			w.Header().Set("X-Sbox-Latest-Seq", strconv.FormatInt(latest, 10))
			jsonOut(w, 200, events)
			return
		}
		after, err := integer(r, "since_seq", 0, 0, 1<<62)
		if err != nil {
			fail(w, err)
			return
		}
		events, more, err := c.Store.EventPage(id, after)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("X-Sbox-Has-More", strconv.FormatBool(more))
		jsonOut(w, 200, events)
		return
	case "POST attachments":
		e = c.uploadAttachment(w, r, id)
		if e == nil {
			return
		}
	case "GET terminal":
		c.terminal(w, r, id)
		return
	default:
		if aid, ok := strings.CutPrefix(rest, "attachments/"); ok && r.Method == "GET" {
			e = c.serveAttachment(w, r, id, aid)
			if e == nil {
				return
			}
		} else if name, ok := strings.CutPrefix(rest, "logs/"); ok && r.Method == "GET" && safeName.MatchString(name) {
			e = c.readCommandLog(w, r, id, name)
			if e == nil {
				return
			}
		} else if name, ok := strings.CutPrefix(rest, "artifacts/"); ok && r.Method == "GET" {
			e = c.read(w, r, id, name)
			if e == nil {
				return
			}
		} else if name, ok := strings.CutPrefix(rest, "sessions/"); ok && r.Method == http.MethodDelete {
			e = c.deletePiSession(id, name)
		} else if name, ok := strings.CutPrefix(rest, "snapshots/"); ok && r.Method == http.MethodDelete && safeName.MatchString(name) {
			e = c.pruneSnapshots(id, time.Time{}, name)
		} else if path, ok := strings.CutPrefix(rest, "snapshots/"); ok && r.Method == "POST" && strings.HasSuffix(path, "/restore") {
			ctx := r.Context()
			if r.Header.Get("X-Sbox-Restore-Profile") == "1" && os.Getenv("SBOX_QUALIFY_RESTORE_PROFILE") == "1" {
				start := time.Now()
				ctx = rt.WithRestoreObserver(ctx, func(phase string) {
					log.Printf("SBOX REST restore phase +%s %s", time.Since(start), phase)
				})
				defer rt.ObserveRestorePhase(ctx, "HTTP response written")
			}
			e = c.checkpoint(ctx, id, "", strings.TrimSuffix(path, "/restore"), false)
		} else {
			jsonOut(w, 404, map[string]string{"error": "unknown task operation"})
			return
		}
	}
	if e != nil {
		fail(w, e)
		return
	}
	w.WriteHeader(204)
}
func integer(r *http.Request, key string, def, minVal, maxVal int64) (int64, error) {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def, nil
	}
	n, e := strconv.ParseInt(v, 10, 64)
	if e != nil || n < minVal || n > maxVal {
		return 0, invalid("invalid " + key)
	}
	return n, nil
}
func (c *Core) readWorkspace(id, path string) (func(), error) {
	b := c.box(id)
	if !b.workspace.TryRLock() {
		return nil, conflict("workspace restore in progress")
	}
	if err := rt.CheckRestoreResolved(path); err != nil {
		b.workspace.RUnlock()
		return nil, conflict(err.Error())
	}
	return b.workspace.RUnlock, nil
}

func (c *Core) read(w http.ResponseWriter, r *http.Request, id, name string) error {
	if !fs.ValidPath(name) || name == "." {
		return invalid("invalid artifact path")
	}
	open := func(workspace string) (*os.File, error) {
		root, err := os.OpenRoot(workspace)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	}
	if r.URL.Query().Get("download") == "1" {
		workspace := c.workspace(id)
		unlock, e := c.readWorkspace(id, workspace)
		if e != nil {
			return e
		}
		f, e := open(workspace)
		unlock()
		if e != nil {
			if errors.Is(e, errInvalid) {
				return e
			}
			return fmt.Errorf("%w: unavailable file", fs.ErrNotExist)
		}
		defer f.Close()
		st, e := f.Stat()
		if e != nil {
			return e
		}
		if !st.Mode().IsRegular() {
			return invalid("artifact must be a regular file")
		}
		base := filepath.Base(name)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": base}))
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, base, st.ModTime(), f)
		return nil
	}
	return c.readRange(w, r, id, open)
}

func (c *Core) readRange(w http.ResponseWriter, r *http.Request, id string, open func(string) (*os.File, error)) error {
	offset, e := integer(r, "offset", 0, 0, 1<<60)
	if e != nil {
		return e
	}
	limit, e := integer(r, "limit", 8192, 1, 65536)
	if e != nil {
		return e
	}
	workspace := c.workspace(id)
	unlock, e := c.readWorkspace(id, workspace)
	if e != nil {
		return e
	}
	f, e := open(workspace)
	unlock()
	if e != nil {
		if errors.Is(e, errInvalid) {
			return e
		}
		return fmt.Errorf("%w: unavailable file", fs.ErrNotExist)
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return e
	}
	if !st.Mode().IsRegular() {
		return invalid("artifact must be a regular file")
	}
	size := st.Size()
	if offset > size {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		w.WriteHeader(416)
		return nil
	}
	n := min(limit, size-offset)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	w.Header().Set("Accept-Ranges", "bytes")
	if n > 0 {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+n-1, size))
		w.WriteHeader(206)
	}
	_, e = io.Copy(w, io.NewSectionReader(f, offset, n))
	return e
}
func (c *Core) patch(w http.ResponseWriter, r *http.Request, t state.Task) (result error) {
	var in struct {
		Name            *string `json:"name"`
		ModelID         *string `json:"model_id"`
		ThinkingLevel   *string `json:"thinking_level"`
		Resume          bool    `json:"resume"`
		Engine, Network *string
		Budget          *float64 `json:"budget_usd"`
		TokenLimit      *int64   `json:"token_limit"`
	}
	if e := body(w, r, &in); e != nil {
		return e
	}
	b := c.box(t.ID)
	b.op.Lock()
	defer b.op.Unlock()
	t, e := c.Store.Get(t.ID)
	if e != nil {
		return e
	}
	name := t.Name
	if in.Name != nil {
		name = strings.TrimSpace(*in.Name)
		if name == "" || len(name) > 120 {
			return invalid("task name must be 1 to 120 characters")
		}
	}
	engine, network := t.Engine, t.Network
	if in.Engine != nil {
		engine = *in.Engine
	}
	if in.Network != nil {
		network = *in.Network
	}
	if !validConfig(engine, network) {
		return invalid("unknown engine or network policy")
	}
	if t.IsMaster() {
		if (in.TokenLimit != nil && *in.TokenLimit != 0) || (in.Budget != nil && *in.Budget != 0) {
			return invalid("master task does not accept a non-zero token or USD budget limit")
		}
	}
	if in.TokenLimit != nil && (*in.TokenLimit < 0 || *in.TokenLimit > state.MaxTokenLimit || (*in.TokenLimit > 0 && *in.TokenLimit < t.AccountedTokens()+t.HeldTokens)) {
		return invalid("token limit below committed usage or outside range")
	}
	savedConfig := false
	candidate := t
	if t.Role == "master" && engine != "pi" {
		return invalid("the master uses Pi")
	}
	candidate.Engine = engine
	if in.Budget != nil {
		candidate.Budget = *in.Budget
	}
	if in.ModelID != nil && *in.ModelID != t.ModelID {
		if t.State == "RUNNING" || t.State == "INTERRUPTING" {
			return conflict("change model between turns")
		}
		candidate.ModelID = *in.ModelID
		candidate.ThinkingLevel = ""
	}
	if in.ThinkingLevel != nil {
		candidate.ThinkingLevel = *in.ThinkingLevel
	}
	if in.ModelID != nil || in.ThinkingLevel != nil || in.Engine != nil {
		if err := c.setTaskModel(&candidate, candidate.ModelID, candidate.ThinkingLevel); err != nil {
			return err
		}
	}
	if in.Budget != nil && (*in.Budget < 0 || *in.Budget > 1e6 || (*in.Budget > 0 && (!c.priced(candidate.ModelID) || *in.Budget < t.Spent+t.Held))) {
		return invalid("budget below committed spending or outside range")
	}
	if engine != t.Engine || candidate.ModelID != t.ModelID {
		if t.State == "RUNNING" || t.State == "INTERRUPTING" {
			return conflict("change engine between turns")
		}
		if e = c.release(t.ID, b, false); e != nil {
			return e
		}
	}
	if candidate.ModelID == t.ModelID && candidate.ThinkingLevel != t.ThinkingLevel {
		b.mu.Lock()
		s := b.agent
		b.mu.Unlock()
		if s != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			if err := s.SetThinkingLevel(ctx, candidate.ThinkingLevel); err != nil {
				return err
			}
			defer func() {
				if result != nil && !savedConfig {
					rollback, end := context.WithTimeout(context.Background(), 3*time.Second)
					defer end()
					result = errors.Join(result, s.SetThinkingLevel(rollback, t.ThinkingLevel))
				}
			}()
		}
	}
	if network != t.Network {
		if c.Runtime.Capabilities()[network] != "configured" {
			return fmt.Errorf("%w: %s network adapter unavailable", rt.ErrUnavailable, network)
		}
		b.mu.Lock()
		nodes := make([]*rt.Node, 0, len(b.nodes))
		for _, n := range b.nodes {
			nodes = append(nodes, n)
		}
		b.mu.Unlock()
		var changed []*rt.Node
		defer func() {
			if result == nil || savedConfig {
				return
			}
			rollback, end := context.WithTimeout(context.Background(), 5*time.Second)
			defer end()
			var recovery error
			for _, n := range changed {
				recovery = errors.Join(recovery, n.SetNetwork(rollback, t.Network))
			}
			if recovery != nil {
				// A mixed policy cannot continue to admit command or shell traffic.
				result = errors.Join(result, recovery, c.set(t.ID, "FAILED"), c.release(t.ID, b, true))
			}
		}()
		for _, n := range nodes {
			changed = append(changed, n)
			if err := n.SetNetwork(r.Context(), network); err != nil {
				return err
			}
		}
	}
	var saved state.Task
	err := c.Store.Update(t.ID, "task.updated", func(v *state.Task) error {
		replenished := false
		if in.TokenLimit != nil {
			if *in.TokenLimit > 0 && *in.TokenLimit < v.AccountedTokens()+v.HeldTokens {
				return conflict("tokens already committed")
			}
			replenished = *in.TokenLimit > v.TokenLimit || (*in.TokenLimit == 0 && v.TokenLimit > 0)
			v.TokenLimit = *in.TokenLimit
		}
		if in.Budget != nil {
			if *in.Budget > 0 && *in.Budget < v.Spent+v.Held {
				return conflict("budget is already committed")
			}
			replenished = replenished || *in.Budget > v.Budget || (*in.Budget == 0 && v.Budget > 0)
			v.Budget = *in.Budget
		}
		if v.State == "IDLE" && v.Exhausted() {
			v.State = "PAUSED"
		}
		if in.Resume && (v.State != "PAUSED" || !v.CanResumeBudget()) {
			return conflict("the paused request still exceeds available budget or the task is not paused")
		}
		if (replenished || in.Resume) && v.CanResumeBudget() {
			v.Blocked = nil
			if v.State == "PAUSED" {
				v.State = "IDLE"
			}
		}
		v.Name = name
		v.ModelID = candidate.ModelID
		v.ThinkingLevel = candidate.ThinkingLevel
		v.Engine = engine
		v.Network = network
		saved = *v
		return nil
	})
	if err != nil {
		return err
	}
	savedConfig = true
	b.mu.Lock()
	active := b.agent != nil
	b.mu.Unlock()
	if active {
		if err = c.instructions(saved); err != nil {
			return errors.Join(err, c.release(t.ID, b, true), c.set(t.ID, "FAILED"))
		}
	}
	return nil
}

var upgrade = websocket.Upgrader{CheckOrigin: sameOrigin, HandshakeTimeout: 4 * time.Second}

func cwrite(ws *websocket.Conn, typ int, b []byte) error {
	ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return ws.WriteMessage(typ, b)
}
func watchPeer(ctx context.Context, ws *websocket.Conn, write io.Writer, resize func(uint16, uint16) error) context.Context {
	life, end := context.WithCancel(ctx)
	go func() {
		defer end()
		ws.SetReadLimit(64 << 10)
		for {
			typ, b, e := ws.ReadMessage()
			if e != nil {
				return
			}
			if resize != nil && typ == websocket.TextMessage {
				var size struct{ Cols, Rows uint16 }
				if len(b) > 128 || json.Unmarshal(b, &size) != nil || size.Cols == 0 || size.Rows == 0 || resize(size.Cols, size.Rows) != nil {
					return
				}
				continue
			}
			if write == nil || typ != websocket.BinaryMessage {
				return
			}
			if _, e = write.Write(b); e != nil {
				return
			}
		}
	}()
	return life
}
func (c *Core) stream(w http.ResponseWriter, r *http.Request, id string, after int64) {
	ws, e := upgrade.Upgrade(w, r, nil)
	if e != nil {
		return
	}
	defer ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(time.Minute))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(time.Minute)) })
	ctx := watchPeer(r.Context(), ws, nil, nil)
	keep := time.NewTicker(20 * time.Second)
	defer keep.Stop()
	samples, unsubscribe := c.box(id).subscribeSamples()
	defer unsubscribe()
	batchFrames := r.URL.Query().Get("format") == "batch-v1"
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.ctx.Done():
			return
		case <-keep.C:
			if cwrite(ws, websocket.PingMessage, nil) != nil {
				return
			}
		default:
		}
		wake := c.Store.Wait(id)
		events, more, e := c.Store.EventPage(id, after)
		if e != nil {
			return
		}
		// Preserve the one-event wire format by default. The browser can
		// accept a whole already-committed page without a callback per token.
		if batchFrames && len(events) > 1 {
			buf, err := json.Marshal(events)
			if err != nil {
				panic(err)
			}
			if cwrite(ws, websocket.TextMessage, buf) != nil {
				return
			}
			after = events[len(events)-1].Seq
		} else {
			for _, ev := range events {
				buf, e := json.Marshal(ev)
				if e != nil {
					panic(e)
				}
				if cwrite(ws, websocket.TextMessage, buf) != nil {
					return
				}
				after = ev.Seq
			}
		}
		if more {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-c.ctx.Done():
			return
		case <-wake:
		case sample := <-samples:
			if cwrite(ws, websocket.TextMessage, sample) != nil {
				return
			}
		case <-keep.C:
			if cwrite(ws, websocket.PingMessage, nil) != nil {
				return
			}
		}
	}
}
func (c *Core) terminal(w http.ResponseWriter, r *http.Request, id string) {
	name, mode := r.URL.Query().Get("node"), r.URL.Query().Get("mode")
	if mode != "shell" && mode != "serial" {
		fail(w, invalid("invalid terminal mode"))
		return
	}
	b := c.box(id)
	if !websocket.IsWebSocketUpgrade(r) {
		// Browsers only expose a generic connection failure for a rejected upgrade.
		// Their subsequent diagnostic GET must never launch another node.
		b.mu.Lock()
		err := b.nodeStartErrors[name]
		b.mu.Unlock()
		if err == nil {
			err = invalid("terminal requires a WebSocket connection")
		}
		fail(w, err)
		return
	}
	ctx, end := context.WithCancel(r.Context())
	endOnShutdown := context.AfterFunc(c.ctx, end)
	defer endOnShutdown()
	defer end()
	n, jid, shell, err := c.admitTerminal(ctx, id, name, b, mode == "shell")
	if err != nil {
		fail(w, err)
		return
	}
	var ch <-chan []byte
	var conn io.ReadWriteCloser
	var e error
	if mode == "shell" {
		defer c.finishJob(id, b, jid, shell)
		conn, e = n.Terminal(ctx, jid)
		if e != nil {
			fail(w, e)
			return
		}
		defer conn.Close()
	} else {
		ch = n.Serial(ctx)
	}
	ws, e := upgrade.Upgrade(w, r, nil)
	if e != nil {
		return
	}
	defer ws.Close()
	closeOnRevocation := context.AfterFunc(ctx, func() { ws.Close() })
	defer closeOnRevocation()
	var resize func(uint16, uint16) error
	if conn != nil {
		resize = func(cols, rows uint16) error { return n.ResizeTerminal(ctx, jid, cols, rows) }
	}
	peer := watchPeer(ctx, ws, conn, resize)
	if conn != nil {
		closed := context.AfterFunc(peer, func() { conn.Close() })
		defer closed()
		buf := make([]byte, 32<<10)
		for {
			num, e := conn.Read(buf)
			if num > 0 && cwrite(ws, websocket.BinaryMessage, buf[:num]) != nil {
				return
			}
			if e != nil {
				return
			}
		}
	}
	for {
		select {
		case <-peer.Done():
			return
		case <-c.ctx.Done():
			return
		case data, ok := <-ch:
			if !ok || cwrite(ws, websocket.BinaryMessage, data) != nil {
				return
			}
		}
	}
}
