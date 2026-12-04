// sbox-mcp translates MCP stdio tools into the same REST operations as
// the workbench. It has no task database, execution engine or credentials store.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"inputSchema"`
}
type field struct {
	name, typ string
	required  bool
}

func def(name, desc string, fields ...field) tool {
	p := map[string]any{}
	req := []string{}
	for _, f := range fields {
		v := map[string]any{"type": f.typ}
		if f.name == "nodes" {
			v["items"] = map[string]any{"type": "object", "properties": map[string]any{"kernel_profile": map[string]string{"type": "string", "description": "Trusted L3 kernel profile"}, "source_read_only": map[string]string{"type": "boolean"}, "name": map[string]string{"type": "string"}, "level": map[string]any{"enum": []string{"L1", "L2", "L3"}}}, "required": []string{"name", "level"}}
		}
		p[f.name] = v
		if f.required {
			req = append(req, f.name)
		}
	}
	return tool{name, desc, map[string]any{"type": "object", "properties": p, "required": req, "additionalProperties": false}}
}

var task = field{"task_id", "string", true}
var message = field{"text", "string", true}
var profile = field{"model_id", "string", false}
var thinking = field{"thinking_level", "string", false}
var catalog = []tool{def("task_create", "Create a task with isolated compute nodes", field{"name", "string", true}, profile, thinking, field{"nodes", "array", false}, field{"engine", "string", false}, field{"network", "string", false}, field{"token_limit", "integer", false}, field{"budget_usd", "number", false}), def("task_prompt", "Start an agent turn", task, message), def("task_steer", "Steer the active turn", task, message), def("task_interrupt", "Interrupt the agent and all active commands", task), def("task_status", "Read durable task state", task), def("snapshot_list", "List saved checkpoints", task), def("task_patch", "Change task configuration", task, profile, thinking, field{"token_limit", "integer", false}, field{"budget_usd", "number", false}, field{"network", "string", false}), def("task_resume", "Resume a paused task with sufficient quota", task), def("snapshot_create", "Checkpoint an idle Pi task with only L2 nodes", task, field{"tag", "string", true}), def("snapshot_restore", "Restore a saved Pi checkpoint on an L2 topology", task, field{"snapshot_id", "string", true}), def("artifact_read", "Read a bounded byte range from a task artifact", task, field{"path", "string", true}, field{"offset", "integer", false}, field{"limit", "integer", false}),
	def("task_events", "Read durable events and assistant replies after a sequence number", task, field{"since_seq", "integer", false}),
	def("task_board", "Read the task progress board", task),
	def("task_report", "Read worker reports", task),
	def("deliverable_list", "List saved deliverables", task),
	def("deliverable_read", "Read a byte range from a saved deliverable", task, field{"deliverable_id", "string", true}, field{"offset", "integer", false}, field{"limit", "integer", false}),
	def("task_delete", "Release and delete a worker task", task),
	def("model_list", "List registered models and capabilities"),
}

type rpc struct {
	JSONRPC string
	ID      json.RawMessage
	Method  string
	Params  json.RawMessage
}

var segment = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

var client = http.Client{Timeout: 3 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func call(ctx context.Context, base, token, name string, in map[string]any) (any, error) {
	method, path := "POST", "/tasks"
	id, _ := in["task_id"].(string)
	delete(in, "task_id")
	if name != "task_create" && name != "model_list" {
		if !segment.MatchString(id) {
			return nil, errors.New("invalid task_id")
		}
		path += "/" + id
	}
	switch name {
	case "task_create":
	case "task_prompt", "task_steer", "task_interrupt":
		path += "/" + strings.TrimPrefix(name, "task_")
	case "task_resume":
		in["resume"] = true
		fallthrough
	case "task_patch":
		method = "PATCH"
	case "snapshot_list":
		path += "/snapshots"
		fallthrough
	case "task_status":
		method = "GET"
	case "snapshot_create":
		path += "/snapshots"
	case "snapshot_restore":
		sid, _ := in["snapshot_id"].(string)
		if !segment.MatchString(sid) {
			return nil, errors.New("invalid snapshot_id")
		}
		path += "/snapshots/" + sid + "/restore"
		delete(in, "snapshot_id")
	case "model_list":
		method, path = "GET", "/models"
	case "task_delete":
		method = "DELETE"
	case "task_events", "task_board", "task_report", "deliverable_list":
		method = "GET"
		path += "/" + map[string]string{"task_events": "events", "task_board": "board", "task_report": "reports", "deliverable_list": "deliverables"}[name]
		if v, ok := in["since_seq"]; ok {
			n, ok := v.(float64)
			if !ok || n < 0 || float64(int64(n)) != n {
				return nil, errors.New("expected non-negative since_seq")
			}
			path += "?since_seq=" + strconv.FormatInt(int64(n), 10)
		}
	case "artifact_read", "deliverable_read":
		method = "GET"
		f, _ := in["path"].(string)
		prefix := "/artifacts/"
		if name == "deliverable_read" {
			f, _ = in["deliverable_id"].(string)
			if !segment.MatchString(f) {
				return nil, errors.New("invalid deliverable_id")
			}
			prefix = "/deliverables/"
		}
		for _, s := range strings.Split(f, "/") {
			if s == "" || s == "." || s == ".." {
				return nil, errors.New("invalid artifact path")
			}
		}
		parts := strings.Split(f, "/")
		for i, p := range parts {
			parts[i] = url.PathEscape(p)
		}
		q := url.Values{}
		for _, key := range []string{"offset", "limit"} {
			if n, ok := in[key].(float64); ok {
				if float64(int64(n)) != n {
					return nil, errors.New("expected integer")
				}
				q.Set(key, strconv.FormatInt(int64(n), 10))
			}
		}
		path += prefix + strings.Join(parts, "/") + "?" + q.Encode()
	default:
		return nil, errors.New("unknown tool")
	}
	var body io.Reader
	if method == "POST" || method == "PATCH" {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	r, e := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+"/api/v1"+path, body)
	if e != nil {
		return nil, e
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	res, e := client.Do(r)
	if e != nil {
		return nil, e
	}
	defer res.Body.Close()
	out, e := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if e != nil {
		return nil, e
	}
	if (name == "artifact_read" || name == "deliverable_read") && res.StatusCode < 300 && (!utf8.Valid(out) || bytes.IndexByte(out, 0) >= 0) {
		return map[string]any{"isError": false, "content": []any{map[string]any{"type": "resource", "resource": map[string]string{"uri": "sbox://task" + strings.Split(path, "?")[0], "mimeType": "application/octet-stream", "blob": base64.StdEncoding.EncodeToString(out)}}}}, nil
	}
	msg := string(out)
	if res.StatusCode == 204 {
		msg = "OK"
	}
	return map[string]any{"isError": res.StatusCode >= 300, "content": []any{map[string]any{"type": "text", "text": msg}}}, nil
}
func serve(in io.Reader, out io.Writer, base, token string) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	encoder := json.NewEncoder(out)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var writes, activeMu sync.Mutex
	var writeErr error
	var workers sync.WaitGroup
	active := make(map[string]context.CancelFunc)
	respond := func(id json.RawMessage, result any, code int, msg string) {
		frame := map[string]any{"jsonrpc": "2.0", "id": id}
		if code != 0 {
			frame["error"] = map[string]any{"code": code, "message": msg}
		} else {
			frame["result"] = result
		}
		writes.Lock()
		defer writes.Unlock()
		if writeErr == nil {
			writeErr = encoder.Encode(frame)
			if writeErr != nil {
				stop()
			}
		}
	}
	for scanner.Scan() {
		var r rpc
		err := json.Unmarshal(scanner.Bytes(), &r)
		var result any
		code := 0
		msg := ""
		if err != nil {
			code, msg = -32700, "parse error"
		} else if r.JSONRPC != "2.0" || r.Method == "" {
			code, msg = -32600, "invalid request"
		} else if len(r.ID) == 0 {
			if r.Method == "notifications/cancelled" {
				var note struct{ RequestID json.RawMessage }
				if json.Unmarshal(r.Params, &note) == nil {
					activeMu.Lock()
					if cancel := active[string(note.RequestID)]; cancel != nil {
						cancel()
					}
					activeMu.Unlock()
				}
			}
			continue
		} else {
			switch r.Method {
			case "initialize":
				var init struct{ ProtocolVersion string }
				json.Unmarshal(r.Params, &init)
				v := init.ProtocolVersion
				switch v {
				case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
				default:
					v = "2025-06-18"
				}
				result = map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "sbox", "version": "0.1.0"}}
			case "ping":
				result = map[string]any{}
			case "tools/list":
				result = map[string]any{"tools": catalog}
			case "tools/call":
				var p struct {
					Name      string
					Arguments map[string]any
				}
				if e := json.Unmarshal(r.Params, &p); e != nil {
					code, msg = -32602, e.Error()
				} else {
					key := string(r.ID)
					activeMu.Lock()
					_, duplicate := active[key]
					limit := 16
					if p.Name == "task_interrupt" {
						limit += 2
					}
					if duplicate || len(active) >= limit {
						activeMu.Unlock()
						code, msg = -32600, "duplicate active request ID"
						if !duplicate {
							code, msg = -32000, "too many active requests"
						}
						break
					}
					life, cancel := context.WithCancel(ctx)
					active[key] = cancel
					activeMu.Unlock()
					workers.Go(func() {
						defer cancel()
						value, err := call(life, base, token, p.Name, p.Arguments)
						status, text := 0, ""
						if err != nil {
							status, text = -32602, err.Error()
						}
						if life.Err() != nil {
							status, text = -32800, "request cancelled"
						}
						activeMu.Lock()
						delete(active, key)
						activeMu.Unlock()
						respond(r.ID, value, status, text)
					})
					continue
				}
			default:
				code, msg = -32601, "method not found"
			}
		}
		respond(r.ID, result, code, msg)
	}
	if scanner.Err() != nil {
		stop()
	}
	workers.Wait()
	return errors.Join(scanner.Err(), writeErr)
}
func main() {
	base := os.Getenv("SBOX_URL")
	if base == "" {
		base = "http://127.0.0.1:8173"
	}
	secret := os.Getenv("SBOX_PASSWORD")
	if secret == "" {
		secret = os.Getenv("SBOX_ADMIN_TOKEN")
	}
	if e := serve(os.Stdin, os.Stdout, base, secret); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
