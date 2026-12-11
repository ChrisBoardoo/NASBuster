// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosswax/nasbuster/internal/helper"
)

// A repair that fails once the pool is unmounted (the assembly, the mount)
// is a failure of the helper itself, 502: its answer still carries what the
// helper wants the page to say, the services it left stopped.
func TestHelperFailureKeepsItsParams(t *testing.T) {
	s := &Server{d: Deps{Logger: slog.New(slog.DiscardHandler)}}
	rec := httptest.NewRecorder()
	failed := s.respondHelperError(rec, "pool.resume", &helper.Error{Code: helper.CodeFailed,
		Message: "systemctl exited with 1: Job failed.", Params: map[string]any{"stopped": []string{"docker.service"}}})
	var body struct {
		Error struct {
			Code, Message string
			Params        map[string]any
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !failed || rec.Code != http.StatusBadGateway || body.Error.Code != "helper.failed" {
		t.Fatalf("failed %v, status %d, body %s", failed, rec.Code, rec.Body)
	}
	if got := fmt.Sprint(body.Error.Params["stopped"]); got != "[docker.service]" {
		t.Fatalf("params.stopped = %s, body %s", got, rec.Body)
	}

	// Not a helper error at all (the socket broke): no params, no cause leaked.
	rec = httptest.NewRecorder()
	s.respondHelperError(rec, "pool.resume", fmt.Errorf("read unix @->/run/cwnsb/helper.sock: broken pipe"))
	body.Error.Params = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadGateway || body.Error.Message != "Privileged operation failed" || body.Error.Params != nil {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
}
