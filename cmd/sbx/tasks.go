package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
)

func taskArgs(args []string) (method, path string, body []byte, err error) {
	if len(args) < 2 || args[0] != "task" {
		return "", "", nil, nil
	}
	op := args[1]
	f := flag.NewFlagSet(op, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	method = "GET"
	path = "/tasks"
	var payload any
	if op == "list" && len(args) == 2 {
		return
	}
	if op == "create" {
		name := f.String("name", "", "")
		nodes := f.String("nodes", "", "")
		network := f.String("network", "pull-only", "")
		model := f.String("model", "", "")
		thinking := f.String("thinking", "", "")
		tokens := f.Int64("token-limit", -1, "")
		budget := f.Float64("budget-usd", 0, "")
		ro := f.Bool("source-ro", false, "")
		profiles := map[string]string{}
		f.Func("kernel-profile", "", func(v string) error {
			n, p, ok := strings.Cut(v, ":")
			if !ok {
				return errors.New("expected node:profile")
			}
			profiles[n] = p
			return nil
		})
		if err = f.Parse(args[2:]); err != nil {
			return
		}
		if f.NArg() != 0 {
			err = errors.New("unexpected create argument")
			return
		}
		data := map[string]any{"name": *name, "network": *network, "model_id": *model, "thinking_level": *thinking}
		if *tokens >= 0 {
			data["token_limit"] = *tokens
		}
		if *budget != 0 {
			data["budget_usd"] = *budget
		}
		if *nodes != "" {
			list := []map[string]any{}
			for _, node := range strings.Split(*nodes, ",") {
				n, level, ok := strings.Cut(node, ":")
				if !ok {
					err = errors.New("expected name:level")
					return
				}
				list = append(list, map[string]any{"name": n, "level": level, "source_read_only": *ro, "kernel_profile": profiles[n]})
				delete(profiles, n)
			}
			data["nodes"] = list
		}
		if len(profiles) != 0 {
			err = errors.New("unknown node in kernel profile")
			return
		}
		method = "POST"
		body, err = json.Marshal(data)
		return
	}
	if len(args) < 3 {
		err = errors.New("task ID required")
		return
	}
	id := args[2]
	if len(id) != 24 || strings.ContainsAny(id, "/\\?#% ") {
		err = errors.New("invalid task ID")
		return
	}
	path += "/" + id
	switch op {
	case "status", "board", "report", "deliverables", "interrupt", "resume", "delete":
		if len(args) != 3 {
			err = errors.New("unexpected argument")
			return
		}
		switch op {
		case "board", "deliverables":
			path += "/" + op
		case "report":
			path += "/reports"
		case "interrupt":
			path += "/interrupt"
			method = "POST"
		case "resume":
			method = "PATCH"
			payload = map[string]bool{"resume": true}
		case "delete":
			method = "DELETE"
		}
	case "import":
		from := f.String("from", "", "")
		if err = f.Parse(args[3:]); err != nil {
			return
		}
		if *from == "" || f.NArg() != 0 {
			err = errors.New("import requires --from PATH")
			return
		}
		method = "POST"
		path += "/import"
		payload = map[string]string{"from": *from}
	case "prompt", "steer", "follow-up":
		file := f.String("file", "", "")
		text := f.String("text", "", "")
		if err = f.Parse(args[3:]); err != nil {
			return
		}
		stdin := f.NArg() == 1 && f.Arg(0) == "-"
		if f.NArg() != 0 && !stdin || *file != "" && *text != "" || stdin && (*file != "" || *text != "") {
			err = errors.New("choose one of --file, --text or -")
			return
		}
		if *file != "" || stdin {
			var source io.Reader = os.Stdin
			if *file != "" {
				var opened *os.File
				opened, err = os.Open(*file)
				if err != nil {
					return
				}
				defer opened.Close()
				source = opened
			}
			var raw []byte
			raw, err = io.ReadAll(io.LimitReader(source, (1<<20)+1))
			if err != nil {
				return
			}
			*text = string(raw)
		}
		if len(*text) == 0 || len(*text) > 1<<20 {
			err = errors.New("task prompt must be 1 byte to 1 MiB")
			return
		}
		path += "/" + op
		method = "POST"
		payload = map[string]string{"text": *text}
	case "deliverable-read":
		if len(args) < 4 || len(args[3]) != 24 || strings.ContainsAny(args[3], "/\\?#% ") {
			err = errors.New("deliverable ID required")
			return
		}
		offset := f.Int64("offset", 0, "")
		limit := f.Int64("limit", 8192, "")
		if err = f.Parse(args[4:]); err != nil {
			return
		}
		if f.NArg() != 0 {
			err = errors.New("unexpected range argument")
			return
		}
		q := url.Values{"offset": {strconv.FormatInt(*offset, 10)}, "limit": {strconv.FormatInt(*limit, 10)}}
		path += "/deliverables/" + args[3] + "?" + q.Encode()
	default:
		err = fmt.Errorf("unknown task operation %q", op)
		return
	}
	if payload != nil {
		body, err = json.Marshal(payload)
	}
	return
}
