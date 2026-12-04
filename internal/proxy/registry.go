package proxy

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"sbox/internal/state"
)

type Route struct {
	Profile state.ModelProfile
	key     string
}
type RouteTable struct {
	routes         map[string]Route
	master, worker string
}

func (t *RouteTable) Lookup(id string) (Route, bool) { r, ok := t.routes[id]; return r, ok }
func (t *RouteTable) Default(master bool) string {
	if master {
		return t.master
	}
	return t.worker
}

type ModelView struct {
	state.ModelProfile
	HasKey  bool   `json:"has_key"`
	KeyHint string `json:"key_hint"`
}

func (t *RouteTable) List() []ModelView {
	out := make([]ModelView, 0, len(t.routes))
	for _, id := range slices.Sorted(maps.Keys(t.routes)) {
		r := t.routes[id]
		hint := ""
		if len(r.key) > 8 {
			hint = "..." + r.key[len(r.key)-4:]
		}
		out = append(out, ModelView{r.Profile, r.key != "", hint})
	}
	return out
}

type Registry struct {
	store   *state.Store
	dir     string
	mu      sync.Mutex
	current atomic.Pointer[RouteTable]
}

func (r *Registry) Table() *RouteTable { return r.current.Load() }

var profileID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

func ValidThinking(level string) bool {
	return slices.Contains([]string{"off", "minimal", "low", "medium", "high", "xhigh"}, level)
}
func (p Route) tariff() Tariff {
	m := p.Profile
	return Tariff{Model: m.Upstream, MaxInput: m.ContextWindow, Input: m.Input, Output: m.Output, Cached: m.Cached, CacheWrite: m.CacheWrite}
}
func validateProfile(p state.ModelProfile) error {
	if !profileID.MatchString(p.ID) || strings.TrimSpace(p.Name) == "" || len(p.Name) > 160 || strings.TrimSpace(p.Upstream) == "" || len(p.Upstream) > 256 {
		return errors.New("invalid model ID, name or upstream model")
	}
	if !slices.Contains([]string{"anthropic-messages", "openai-completions", "openai-responses"}, p.API) {
		return errors.New("unsupported model API")
	}
	u, e := url.Parse(p.BaseURL)
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || len(p.BaseURL) > 2048 {
		return errors.New("invalid model base URL")
	}
	loop := strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && loop) {
		return errors.New("model base URL requires HTTPS or loopback HTTP")
	}
	if p.ContextWindow < 1 || p.ContextWindow > 10000000 || p.MaxOutput < 1 || p.MaxOutput > p.ContextWindow {
		return errors.New("max_output must be positive and within context_window")
	}
	if !ValidThinking(p.DefaultThinking) || (!p.Thinking && p.DefaultThinking != "off") {
		return errors.New("invalid default thinking level for model")
	}
	if !p.Enabled && (p.Master || p.Worker) {
		return errors.New("a default model must be enabled")
	}
	if !(Route{Profile: p}).tariff().Unpriced() {
		for _, n := range []int64{p.Input, p.Cached, p.Output, p.CacheWrite} {
			if n < 0 || n > 10000000 {
				return errors.New("supply all four non-negative rates or leave all unpriced")
			}
		}
	}
	return nil
}
func endpoint(base, path string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, "/v1") {
		path = strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

func NewRegistry(s *state.Store, data string, legacy Config) (*Registry, error) {
	r := &Registry{store: s, dir: filepath.Join(data, "credentials")}
	if e := os.MkdirAll(r.dir, 0700); e != nil {
		return nil, e
	}
	st, e := os.Lstat(r.dir)
	if e != nil {
		return nil, e
	}
	if !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("credentials directory must be a private directory")
	}
	imported, e := s.RegistryImported()
	if e != nil {
		return nil, e
	}
	if !imported && legacy.Tariff.Model != "" {
		api := os.Getenv("SBOX_MODEL_API")
		if api == "" {
			api = "anthropic-messages"
		}
		prior := map[string]int64{}
		files, e := filepath.Glob(filepath.Join(data, "tasks", "*", "models.json"))
		if e != nil {
			return nil, e
		}
		for _, file := range files {
			var models struct {
				Providers map[string]struct {
					Models []struct {
						ID        string
						MaxTokens int64
					}
				}
			}
			raw, e := os.ReadFile(file)
			if e == nil && json.Unmarshal(raw, &models) == nil {
				for _, m := range models.Providers["sbox"].Models {
					if m.MaxTokens > 0 {
						prior[m.ID] = m.MaxTokens
					}
				}
			}
		}
		output := int64(0)
		if value := os.Getenv("SBOX_MODEL_OUTPUT_LIMIT"); value != "" {
			output, e = strconv.ParseInt(value, 10, 64)
			if e != nil || output <= 0 {
				return nil, errors.New("invalid SBOX_MODEL_OUTPUT_LIMIT")
			}
		}
		var profiles []state.ModelProfile
		for _, t := range append([]Tariff{legacy.Tariff}, slices.Collect(maps.Values(legacy.Models))...) {
			limit := output
			if limit == 0 {
				limit = prior[t.Model]
			}
			if limit == 0 {
				limit = t.MaxInput
			}
			id := t.Model
			if !profileID.MatchString(id) {
				sum := sha256.Sum256([]byte(id))
				id = fmt.Sprintf("legacy-%x", sum[:8])
			}
			def := len(profiles) == 0
			p := state.ModelProfile{ID: id, Name: t.Model, API: api, BaseURL: legacy.Origin, Upstream: t.Model, ContextWindow: t.MaxInput, MaxOutput: min(limit, t.MaxInput), Input: t.Input, Output: t.Output, Cached: t.Cached, CacheWrite: t.CacheWrite, KeyVersion: "host", DefaultThinking: "off", Enabled: true, Master: def, Worker: def, Updated: state.Now()}
			if e := validateProfile(p); e != nil {
				return nil, e
			}
			profiles = append(profiles, p)
		}
		if e = s.SaveProfiles(profiles, true); e != nil {
			return nil, e
		}
	}
	profiles, e := s.Profiles()
	if e != nil {
		return nil, e
	}
	t := &RouteTable{routes: map[string]Route{}}
	for _, p := range profiles {
		if e = validateProfile(p); e != nil {
			return nil, e
		}
		key := ""
		if p.KeyVersion == "host" {
			if strings.TrimRight(p.BaseURL, "/") == strings.TrimRight(legacy.Origin, "/") {
				key = legacy.Key
			}
		} else if p.KeyVersion != "" {
			keys, e := r.keys(p.ID)
			if e != nil {
				return nil, e
			}
			var ok bool
			key, ok = keys[p.KeyVersion]
			if !ok {
				return nil, fmt.Errorf("missing credential version for profile %s", p.ID)
			}
		}
		t.routes[p.ID] = Route{p, key}
	}
	r.publish(t.routes)
	return r, nil
}

func (r *Registry) keys(id string) (map[string]string, error) {
	f, e := os.OpenFile(filepath.Join(r.dir, id+".key"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return nil, e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 96<<10 {
		return nil, errors.New("invalid protected credential file")
	}
	var keys map[string]string
	e = json.NewDecoder(io.LimitReader(f, 96<<10)).Decode(&keys)
	return keys, e
}
func (r *Registry) writeKeys(id string, keys map[string]string) error {
	if !profileID.MatchString(id) {
		return errors.New("invalid model ID")
	}
	f, e := os.CreateTemp(r.dir, ".key-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if e = json.NewEncoder(f).Encode(keys); e == nil {
		e = f.Sync()
	}
	e = errors.Join(e, f.Close())
	if e != nil {
		return e
	}
	if e = os.Rename(f.Name(), filepath.Join(r.dir, id+".key")); e != nil {
		return e
	}
	d, e := os.Open(r.dir)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
func (r *Registry) publish(routes map[string]Route) {
	t := &RouteTable{routes: routes}
	for id, x := range routes {
		if x.Profile.Master {
			t.master = id
		}
		if x.Profile.Worker {
			t.worker = id
		}
	}
	r.current.Store(t)
}

var ErrModelConflict = errors.New("model changed")

func (r *Registry) Save(p state.ModelProfile, key, revision string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.Table()
	old, exists := t.Lookup(p.ID)
	if exists && revision == "" || revision != "" && (!exists || old.Profile.Updated != revision) {
		return ErrModelConflict
	}
	if p.Enabled {
		if t.Default(true) == "" {
			p.Master = true
		}
		if t.Default(false) == "" {
			p.Worker = true
		}
	}
	if err := validateProfile(p); err != nil {
		return err
	}
	if len(key) > 16384 || strings.ContainsAny(key, "\x00\r\n") {
		return errors.New("invalid API key")
	}
	if key == "" && exists && old.key != "" && strings.TrimRight(old.Profile.BaseURL, "/") != strings.TrimRight(p.BaseURL, "/") {
		return errors.New("supply a new API key when changing the base URL")
	}
	p.KeyVersion = old.Profile.KeyVersion
	actual := old.key
	if key != "" {
		actual = key
		p.KeyVersion = state.ID()
		// Keep the previous committed version readable across a crash before the SQL commit.
		keys := map[string]string{p.KeyVersion: key}
		if old.Profile.KeyVersion != "" && old.Profile.KeyVersion != "host" {
			keys[old.Profile.KeyVersion] = old.key
		}
		if e := r.writeKeys(p.ID, keys); e != nil {
			return e
		}
	}
	p.Updated = state.Now()
	if e := r.store.SaveProfiles([]state.ModelProfile{p}, true); e != nil {
		return e
	}
	routes := maps.Clone(t.routes)
	for id, x := range routes {
		if p.Master {
			x.Profile.Master = false
		}
		if p.Worker {
			x.Profile.Worker = false
		}
		routes[id] = x
	}
	routes[p.ID] = Route{p, actual}
	r.publish(routes)
	if key != "" {
		return r.writeKeys(p.ID, map[string]string{p.KeyVersion: key})
	}
	return nil
}
func (r *Registry) Delete(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.Table()
	if _, ok := t.Lookup(id); !ok {
		return sql.ErrNoRows
	}
	if e := r.store.DeleteProfile(id); e != nil {
		return e
	}
	routes := maps.Clone(t.routes)
	delete(routes, id)
	r.publish(routes)
	e := os.Remove(filepath.Join(r.dir, id+".key"))
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	return e
}
