// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

// serve hands one connection to the server, as Serve does, and tells when
// the server is done with it.
func serve(t *testing.T, e *updateEnv, req Request) (client net.Conn, done <-chan struct{}) {
	t.Helper()
	s := &Server{Ops: e.ops, PeerUID: func(net.Conn) (uint32, error) { return 0, nil }, Logger: quietLogger()}
	client, conn := net.Pipe()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		s.handle(context.Background(), conn)
	}()
	b, _ := json.Marshal(req)
	if _, err := client.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
	return client, finished
}

// A request queued behind an update operation is given up when its caller
// hangs up (the daemon's call timed out): it is never run afterwards for
// nobody (R36, independent review). The server's own context is never
// cancelled by a caller leaving; the wait has to see the connection.
func TestRequestGivenUpWhenItsCallerLeaves(t *testing.T) {
	e := newUpdateEnv(t)
	if err := e.ops.updateMu.lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	unlocked := false
	t.Cleanup(func() {
		if !unlocked {
			e.ops.updateMu.unlock()
		}
	})
	client, done := serve(t, e, Request{Op: OpUpdateRefresh})
	client.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the request still waits after its caller left")
	}
	unlocked = true
	e.ops.updateMu.unlock()
	if len(e.started) != 0 {
		t.Fatalf("run for nobody: %v", e.started)
	}
}

// A caller that stays waits for the lock, and its request runs.
func TestRequestWaitsWhileItsCallerStays(t *testing.T) {
	e := newUpdateEnv(t)
	if err := e.ops.updateMu.lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	client, done := serve(t, e, Request{Op: OpUpdateRefresh})
	defer client.Close()
	select {
	case <-done:
		e.ops.updateMu.unlock()
		t.Fatal("the request did not wait for the lock")
	case <-time.After(200 * time.Millisecond):
	}
	e.ops.updateMu.unlock()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(client).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var resp Response
	if err := json.Unmarshal(line, &resp); err != nil || !resp.OK {
		t.Fatalf("response %s (%v)", line, err)
	}
	<-done
	if len(e.started) != 1 {
		t.Fatalf("units started: %v", e.started)
	}
}
