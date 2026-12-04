package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

func workerArgs(args []string) (method, path string, body []byte, err error) {
	if len(args) == 0 {
		return "", "", nil, nil
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var data any
	switch args[0] {
	case "bg":
		if len(args) < 2 {
			return "", "", nil, errors.New("usage: sbx bg start|stop|list|logs")
		}
		stage := f.Bool("stage-bin", false, "")
		tail := f.Int("tail", 8192, "")
		if err = f.Parse(args[2:]); err != nil {
			return
		}
		a := f.Args()
		payload := map[string]any{}
		if len(a) > 0 {
			payload["node"] = a[0]
		}
		if len(a) > 1 {
			payload["name"] = a[1]
		}
		switch args[1] {
		case "start":
			if len(a) < 4 || a[2] != "--" {
				return "", "", nil, errors.New("expected NODE NAME -- PROGRAM [ARG...]")
			}
			payload["stage_bin"] = *stage
			payload["argv"] = a[3:]
		case "stop", "logs":
			if len(a) != 2 {
				return "", "", nil, errors.New("expected NODE NAME")
			}
			if args[1] == "logs" {
				payload["limit"] = *tail
				payload["tail"] = true
			}
		case "list":
			if len(a) > 1 {
				return "", "", nil, errors.New("expected at most one NODE")
			}
		default:
			return "", "", nil, errors.New("unknown bg operation")
		}
		body, err = json.Marshal(payload)
		return "POST", "/bg-" + args[1], body, err
	case "board":
		if len(args) == 2 && args[1] == "get" {
			return "GET", "/board", nil, nil
		}
		if len(args) < 2 || args[1] != "set" {
			return "", "", nil, errors.New("usage: sbx board get | board set --phase PHASE --current TEXT --steps JSON")
		}
		phase := f.String("phase", "", "")
		current := f.String("current", "", "")
		steps := f.String("steps", "[]", "")
		if err = f.Parse(args[2:]); err != nil {
			return
		}
		if !json.Valid([]byte(*steps)) {
			err = errors.New("invalid steps JSON")
			return
		}
		path = "/board"
		data = map[string]any{"phase": *phase, "current": *current, "steps": json.RawMessage(*steps)}
	case "save":
		kind := f.String("kind", "", "")
		name := f.String("name", "", "")
		source := f.String("path", "", "")
		summary := f.String("summary", "", "")
		if err = f.Parse(args[1:]); err != nil {
			return
		}
		path = "/save"
		data = map[string]string{"kind": *kind, "name": *name, "path": *source, "summary": *summary}
	case "report":
		status := f.String("status", "", "")
		summary := f.String("summary", "", "")
		ids := f.String("deliverables", "", "")
		if err = f.Parse(args[1:]); err != nil {
			return
		}
		list := []string{}
		if *ids != "" {
			list = strings.Split(*ids, ",")
		}
		path = "/report"
		data = map[string]any{"status": *status, "summary": *summary, "deliverable_ids": list}
	default:
		return "", "", nil, nil
	}
	if f.NArg() != 0 {
		err = fmt.Errorf("unexpected argument %q", f.Arg(0))
		return
	}
	method = "POST"
	body, err = json.Marshal(data)
	return
}
