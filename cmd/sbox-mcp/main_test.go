package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestStdioInterruptAndCancelWhileToolIsPending(t *testing.T) {
	dispatched := make(chan struct{})
	stop := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tasks/t/prompt":
			io.Copy(io.Discard, r.Body)
			r.Body.Close()
			close(dispatched)
			select {
			case <-r.Context().Done():
			case <-stop:
			}
		case "/api/v1/tasks/t/interrupt":
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer origin.Close()
	defer close(stop)
	input, send := io.Pipe()
	output, write := io.Pipe()
	done := make(chan error, 1)
	go func() { err := serve(input, write, origin.URL, "test"); write.Close(); done <- err }()
	defer send.Close()
	defer output.Close()
	fmt.Fprintln(send, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task_prompt","arguments":{"task_id":"t","text":"wait"}}}`)
	select {
	case <-dispatched:
	case <-time.After(time.Second):
		t.Fatal("prompt did not start")
	}
	fmt.Fprintln(send, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"task_interrupt","arguments":{"task_id":"t"}}}`)
	type frame struct {
		ID     int
		Error  *struct{ Code int }
		Result json.RawMessage
	}
	frames := make(chan frame, 2)
	go func() {
		dec := json.NewDecoder(output)
		for {
			var result frame
			if dec.Decode(&result) != nil {
				return
			}
			frames <- result
		}
	}()
	select {
	case f := <-frames:
		if f.ID != 2 || f.Error != nil {
			t.Fatal(f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow call blocked Interrupt")
	}
	fmt.Fprintln(send, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	select {
	case f := <-frames:
		if f.ID != 1 || f.Error == nil || f.Error.Code != -32800 {
			t.Fatal(f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP call did not observe cancellation")
	}
	send.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
