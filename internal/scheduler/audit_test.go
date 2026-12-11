// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/crosswax/nasbuster/internal/store"
)

// A line of the activity log that cannot be written goes to the daemon's
// journal, rather than nowhere (R46): the end of an update, written once,
// would otherwise leave no trace at all.
func TestAuditFailureGoesToTheJournal(t *testing.T) {
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	st.Close() // every write fails from now on
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	writeAudit(context.Background(), st, logger, store.AuditEntry{Actor: "crosswax", Action: "system.update", Target: "system", Result: "ok", Detail: "system: 14 packages installed"})
	out := buf.String()
	for _, want := range []string{"level=WARN", "could not write to the activity log", "action=system.update", `"system: 14 packages installed"`} {
		if !strings.Contains(out, want) {
			t.Errorf("journal line %q lacks %q", out, want)
		}
	}

	// Written: nothing in the journal.
	ok, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ok.Close() })
	buf.Reset()
	writeAudit(context.Background(), ok, logger, store.AuditEntry{Actor: "scheduler", Action: "scrub", Result: "ok"})
	if buf.Len() != 0 {
		t.Errorf("a written line was logged: %q", buf.String())
	}
}
