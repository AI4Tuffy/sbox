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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	case errors.Is(e, errConflict):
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
	mux.HandleFunc("POST /api/v1/login", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Token string }
		if e := body(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		if !equal(in.Token, c.Token) {
			jsonOut(w, 401, map[string]string{"error": "invalid access token"})
			return
		}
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
	mux.HandleFunc("GET /api/v1/capabilities", func(w http.ResponseWriter, r *http.Request) { jsonOut(w, 200, c.Runtime.Capabilities()) })
	mux.HandleFunc("GET /api/v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		ts, e := c.Store.List()
		if e != nil {
			fail(w, e)
			return
		}
		jsonOut(w, 200, ts)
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
					jsonOut(w, 401, map[string]string{"error": "access token required"})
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
		switch r.Method + " " + r.URL.Path {
		case "GET /status":
			t, e := c.Store.Get(id)
			if e != nil {
				fail(w, e)
				return
			}
			jsonOut(w, 200, t)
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
	t, e := c.Store.Get(id)
	if e != nil {
		fail(w, e)
		return
	}
	rest := r.PathValue("rest")
	switch r.Method + " " + rest {
	case "GET ":
		jsonOut(w, 200, t)
		return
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
		var in struct{ Text string }
		if e = body(w, r, &in); e == nil {
			e = c.message(r.Context(), id, rest, in.Text)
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
		page, err := paginateTimeline(filepath.Join(filepath.Dir(c.workspace(id)), "agent-sessions"), r.URL.Query().Get("file"), offset)
		if err != nil {
			fail(w, err)
			return
		}
		jsonOut(w, 200, page)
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
			e = c.checkpoint(r.Context(), id, in.Tag, "")
		}
	case "GET events", "GET stream":
		after, err := integer(r, "since_seq", 0, 0, 1<<62)
		if err != nil {
			fail(w, err)
			return
		}
		if rest == "stream" {
			c.stream(w, r, id, after)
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
	case "GET terminal":
		c.terminal(w, r, id)
		return
	default:
		if name, ok := strings.CutPrefix(rest, "logs/"); ok && r.Method == "GET" && safeName.MatchString(name) {
			e = c.read(w, r, id, ".sbox/logs/"+name+".log")
			if e == nil {
				return
			}
		} else if name, ok := strings.CutPrefix(rest, "artifacts/"); ok && r.Method == "GET" {
			e = c.read(w, r, id, name)
			if e == nil {
				return
			}
		} else if path, ok := strings.CutPrefix(rest, "snapshots/"); ok && r.Method == "POST" && strings.HasSuffix(path, "/restore") {
			e = c.checkpoint(r.Context(), id, "", strings.TrimSuffix(path, "/restore"))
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
func (c *Core) read(w http.ResponseWriter, r *http.Request, id, name string) error {
	if !fs.ValidPath(name) || name == "." {
		return invalid("invalid artifact path")
	}
	offset, e := integer(r, "offset", 0, 0, 1<<60)
	if e != nil {
		return e
	}
	limit, e := integer(r, "limit", 8192, 1, 65536)
	if e != nil {
		return e
	}
	root, e := os.OpenRoot(c.workspace(id))
	if e != nil {
		return e
	}
	defer root.Close()
	f, e := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if e != nil {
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
	if in.TokenLimit != nil && (*in.TokenLimit < 1 || *in.TokenLimit > state.MaxTokenLimit || *in.TokenLimit < t.AccountedTokens()+t.HeldTokens) {
		return invalid("token limit below committed usage or outside range")
	}
	if in.Budget != nil && (*in.Budget < 0 || *in.Budget > 1e6 || (*in.Budget > 0 && (c.Proxy.Tariff.Unpriced() || *in.Budget < t.Spent+t.Held))) {
		return invalid("budget below committed spending or outside range")
	}
	if engine != t.Engine {
		if t.State == "RUNNING" || t.State == "INTERRUPTING" {
			return conflict("change engine between turns")
		}
		if e = c.release(t.ID, b, false); e != nil {
			return e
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
			if result == nil {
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
	return c.Store.Update(t.ID, "task.updated", func(v *state.Task) error {
		replenished := false
		if in.TokenLimit != nil {
			if *in.TokenLimit < v.AccountedTokens()+v.HeldTokens {
				return conflict("tokens already committed")
			}
			replenished = *in.TokenLimit > v.TokenLimit
			v.TokenLimit = *in.TokenLimit
		}
		if in.Budget != nil {
			if *in.Budget > 0 && *in.Budget < v.Spent+v.Held {
				return conflict("budget is already committed")
			}
			replenished = replenished || *in.Budget > v.Budget || (*in.Budget == 0 && v.Budget > 0)
			v.Budget = *in.Budget
		}
		if replenished && v.State == "PAUSED" && !v.Exhausted() {
			v.State = "IDLE"
		}
		v.Engine = engine
		v.Network = network
		return nil
	})
}
func (c *Core) checkpoint(ctx context.Context, id, tag, snapID string) error {
	if snapID == "" && (strings.TrimSpace(tag) == "" || len(tag) > 100) {
		return invalid("snapshot tag is required")
	}
	b := c.box(id)
	b.op.Lock()
	defer b.op.Unlock()
	b.mu.Lock()
	s := b.agent
	nodes := make([]*rt.Node, 0, len(b.nodes))
	for _, n := range b.nodes {
		nodes = append(nodes, n)
	}
	busy := b.stopping != nil || len(b.jobs) > 0 || b.running
	ctx, end := context.WithTimeout(ctx, 2*time.Minute)
	defer end()
	onShutdown := context.AfterFunc(c.ctx, end)
	defer onShutdown()
	b.opCancel = end
	b.checkpointing = true
	defer func() { b.mu.Lock(); b.opCancel = nil; b.checkpointing = false; b.mu.Unlock() }()
	b.mu.Unlock()
	t, e := c.Store.Get(id)
	if e != nil {
		return e
	}
	if busy || s == nil || len(nodes) != len(t.Nodes) || t.State != "IDLE" || t.Engine != "pi" {
		return conflict("checkpoint requires an idle Pi session and ready L2 nodes")
	}
	root := filepath.Join(c.Data, "snapshots", id)
	if e = os.MkdirAll(root, 0700); e != nil {
		return e
	}
	if snapID == "" {
		path, e := s.SessionPath(ctx)
		if e != nil {
			return e
		}
		if !strings.HasPrefix(path, "/workspace/.sbox/sessions/") || filepath.Clean(path) != path {
			return errors.New("unexpected Pi session location")
		}
		sn := state.Snapshot{ID: state.ID(), Parent: t.Branch, Session: path, Tag: tag, At: state.Now()}
		target := filepath.Join(root, sn.ID)
		if e = c.Runtime.Snapshot(ctx, nodes, target); e != nil {
			return e
		}
		sn.Leaf, e = sessionLeaf(target, sn.Session)
		if e != nil {
			return errors.Join(e, os.RemoveAll(target))
		}
		if e = c.Store.RecordSnapshot(id, sn, false); e != nil {
			return errors.Join(e, os.RemoveAll(target))
		}
		return nil
	}
	ss, e := c.Store.Snapshots(id)
	if e != nil {
		return e
	}
	i := slices.IndexFunc(ss, func(sn state.Snapshot) bool { return sn.ID == snapID })
	if i < 0 {
		return sql.ErrNoRows
	}
	sn := ss[i]
	previous, e := s.SessionPath(ctx)
	if e != nil {
		return e
	}
	checkpoint := filepath.Join(root, sn.ID)
	restored, e := copySession(checkpoint, filepath.Dir(c.workspace(id)), sn.Session)
	if e != nil {
		return e
	}
	newPath := "/workspace/.sbox/sessions/" + restored
	switchAttempted := false

	e = c.Runtime.RestoreWithSession(ctx, nodes, checkpoint, func() error {
		switchAttempted = true
		if e := s.Switch(ctx, newPath); e != nil {
			return e
		}
		if e := s.Clone(ctx); e != nil {
			return e
		}
		if e := c.Store.RecordSnapshot(id, sn, true); e != nil {
			return e
		}
		return nil
	})
	if e != nil {
		if rt.RestoreCommitted(e) {
			c.event(id, "runtime.error", textData("restore committed with a cleanup error: "+e.Error()))
			return e
		}
		if switchAttempted {
			recoverCtx, end := context.WithTimeout(context.Background(), 3*time.Second)
			defer end()
			if err := s.Switch(recoverCtx, previous); err != nil {
				return errors.Join(e, err, c.release(id, b, true), c.set(id, "FAILED"))
			}
		}
		return errors.Join(e, os.Remove(filepath.Join(filepath.Dir(c.workspace(id)), "agent-sessions", restored)))
	}
	return nil
}

var upgrade = websocket.Upgrader{CheckOrigin: sameOrigin, HandshakeTimeout: 4 * time.Second}

func cwrite(ws *websocket.Conn, typ int, b []byte) error {
	ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return ws.WriteMessage(typ, b)
}
func watchPeer(ctx context.Context, ws *websocket.Conn, write io.Writer) context.Context {
	life, end := context.WithCancel(ctx)
	go func() {
		defer end()
		ws.SetReadLimit(64 << 10)
		for {
			typ, b, e := ws.ReadMessage()
			if e != nil {
				return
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
	ctx := watchPeer(r.Context(), ws, nil)
	keep := time.NewTicker(20 * time.Second)
	defer keep.Stop()
	for {
		wake := c.Store.Wait(id)
		events, more, e := c.Store.EventPage(id, after)
		if e != nil {
			return
		}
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
		if more {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-c.ctx.Done():
			return
		case <-wake:
		case <-keep.C:
			if cwrite(ws, websocket.PingMessage, nil) != nil {
				return
			}
		}
	}
}
func (c *Core) terminal(w http.ResponseWriter, r *http.Request, id string) {
	b := c.box(id)
	name, mode := r.URL.Query().Get("node"), r.URL.Query().Get("mode")
	if mode != "shell" && mode != "serial" {
		fail(w, invalid("invalid terminal mode"))
		return
	}
	b.mu.Lock()
	n := b.nodes[name]
	if n == nil || b.stopping != nil || b.checkpointing {
		b.mu.Unlock()
		fail(w, conflict("node is unavailable"))
		return
	}
	ctx, end := context.WithCancel(r.Context())
	endOnShutdown := context.AfterFunc(c.ctx, end)
	defer endOnShutdown()
	defer end()
	jid := state.ID()
	var ch <-chan []byte
	var conn io.ReadWriteCloser
	var e error
	if mode == "shell" {
		t, err := c.Store.Get(id)
		if err != nil || (t.State != "RUNNING" && t.State != "IDLE") {
			b.mu.Unlock()
			if err == nil {
				err = conflict("interactive shell requires a running or idle task")
			}
			fail(w, err)
			return
		}
		// Register before the guest handshake so Interrupt can revoke a pending PTY.
		j := &job{n, make(chan struct{})}
		b.jobs[jid] = j
		b.mu.Unlock()
		defer c.finishJob(id, b, jid, j)
		conn, e = n.Terminal(ctx, jid)
		if e != nil {
			fail(w, e)
			return
		}
		defer conn.Close()
	} else {
		b.mu.Unlock()
		ch = n.Serial(ctx)
	}
	ws, e := upgrade.Upgrade(w, r, nil)
	if e != nil {
		return
	}
	defer ws.Close()
	peer := watchPeer(ctx, ws, conn)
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
