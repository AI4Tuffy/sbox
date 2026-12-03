package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestCHVExecRetriesOnlyBeforeSendingApplicationRequest(t *testing.T) {
	for _, dropResponse := range []bool{false, true} {
		name := "accepted"
		if dropResponse {
			name = "response-lost"
		}
		t.Run(name, func(t *testing.T) {
			served := make(chan error, 2)
			dials := 0
			dial := func(context.Context) (net.Conn, error) {
				dials++
				if dials > 2 {
					return nil, errors.New("unexpected redial after application request")
				}
				client, guest := net.Pipe()
				go func(dropHandshake bool) {
					served <- serveInterruptedCHVHandshake(guest, dropHandshake, dropResponse)
				}(dials == 1)
				return client, nil
			}
			node := &Node{transport: dialCHV(dial)}
			result, err := node.Exec(t.Context(), "once", []string{"true"}, time.Second)
			if dropResponse {
				if !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "read guest exec response") {
					t.Fatalf("lost reply should report ambiguous execution without redialing: %+v %v", result, err)
				}
			} else if err != nil || result.ID != "once" {
				t.Fatalf("exec after interrupted handshake: %+v %v", result, err)
			}
			if dials != 2 {
				t.Fatalf("attempted %d connections, want one aborted handshake and one application request", dials)
			}
			for range 2 {
				if err := <-served; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func serveInterruptedCHVHandshake(conn net.Conn, dropHandshake, dropResponse bool) error {
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	if line, err := reader.ReadString('\n'); err != nil || line != "CONNECT 1024\n" {
		return fmt.Errorf("CHV handshake %q: %v", line, err)
	}
	if dropHandshake {
		return nil
	}
	if _, err := io.WriteString(conn, "OK 54321\n"); err != nil {
		return err
	}
	var message request
	if err := json.NewDecoder(reader).Decode(&message); err != nil {
		return err
	}
	if message.ID != "once" || message.Op != "exec" {
		return fmt.Errorf("unexpected guest request: %+v", message)
	}
	if !dropResponse {
		return json.NewEncoder(conn).Encode(Result{OK: true, ID: message.ID})
	}
	return nil
}
