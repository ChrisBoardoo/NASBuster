// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/crosswax/nasbuster/internal/apps"
	"github.com/crosswax/nasbuster/internal/updates"
)

// A unit started again under the same name keeps, in `journalctl -u`, the
// lines of its earlier runs (seen in the lab: a search that could not reach
// its source was reported as the refused signature of the search before).
func TestAFailureIsReadFromThisRunOnly(t *testing.T) {
	e := newUpdateEnv(t)
	refresh := apps.JobUnit(apps.UpdateRefreshJob)
	e.past[refresh] = strings.Split(aptOutput(t, "update: signed by another key"), "\n")
	e.units[refresh] = "failed"
	e.journal[refresh] = strings.Split(aptOutput(t, "update: a source does not answer"), "\n")
	st := e.status()
	if st.Refresh.Kind != updates.RefreshUnreachable {
		t.Errorf("kind %q, from the lines of an earlier run: %v", st.Refresh.Kind, st.Refresh.Log)
	}

	// The same for the update itself: the cause of last week's failure is
	// not the cause of today's.
	update := apps.JobUnit(apps.UpdateJob)
	e.past[update] = []string{"E: dpkg was interrupted, you must manually run 'dpkg --configure -a' to correct the problem."}
	e.units[update] = "failed"
	e.journal[update] = []string{"E: Sub-process /usr/bin/dpkg returned an error code (1)"}
	st = e.status()
	if got := updates.JobFailure(st.Job.Log); got != "" || len(st.Job.Log) != 1 {
		t.Errorf("failure %q from %v", got, st.Job.Log)
	}

	// A unit systemd gives no invocation for has no journal to read.
	if j := apps.ParseJob("LoadState=loaded\nActiveState=failed\nResult=exit-code\nInvocationID=x; rm\n"); j.Invocation != "" {
		t.Errorf("invocation %q accepted", j.Invocation)
	}
}

// The daemon records how an update ended from this reading: a unit systemd
// could not describe must not read as a unit that is gone.
func TestUpdateStatusFailsWhenAUnitCannotBeRead(t *testing.T) {
	for _, job := range []string{apps.UpdateJob, apps.UpdateRefreshJob} {
		e := newUpdateEnv(t)
		e.units[apps.JobUnit(job)] = "activating"
		e.showFails[apps.JobUnit(job)] = true
		if st, err := e.ops.updateStatus(context.Background()); err == nil || err.Code != CodeFailed {
			t.Errorf("%s unreadable: status %+v, err %v", job, st, err)
		}
	}
}

// The other side of TestUpdateStartRefusals: what an update would cut does
// not start while one installs.
func TestNothingAnUpdateWouldCutStartsDuringOne(t *testing.T) {
	ctx := context.Background()
	update := apps.JobUnit(apps.UpdateJob)
	ran := 0
	op := func() (any, *Error) { ran++; return nil, nil }

	e := newUpdateEnv(t)
	e.units[update] = "activating"
	if _, err := e.ops.exclusive(ctx, "tank", op); err == nil || err.Code != CodeUpdating || ran != 0 {
		t.Fatalf("pool operation during an update: %v, ran %d", err, ran)
	}
	if held := e.ops.heldPools(); len(held) != 0 {
		t.Errorf("the refused operation still holds %v", held)
	}
	for _, job := range []string{"app-portainer", apps.EngineJob, apps.InitramfsJob, "import-photos", "replace-tank", "balance-tank", "resync-tank"} {
		if err := e.ops.startJob(ctx, job, "", nil, nil, nil, []string{"/usr/bin/true"}); err == nil || err.Code != CodeUpdating {
			t.Errorf("%s during an update: %v", job, err)
		}
	}
	if len(e.started) != 0 {
		t.Fatalf("started during an update: %v", e.started)
	}
	// What an update does not cut goes on starting.
	for _, job := range []string{"scrub-tank", apps.LocateJob} {
		if err := e.ops.startJob(ctx, job, "", nil, nil, nil, []string{"/usr/bin/true"}); err != nil {
			t.Errorf("%s during an update: %v", job, err)
		}
	}
	if len(e.started) != 2 {
		t.Errorf("started: %v", e.started)
	}

	// No answer about the update is no.
	e = newUpdateEnv(t)
	e.showFails[update] = true
	if _, err := e.ops.exclusive(ctx, "tank", op); err == nil || err.Code != CodeFailed || ran != 0 {
		t.Errorf("pool operation, update unreadable: %v, ran %d", err, ran)
	}
	if err := e.ops.startJob(ctx, "app-portainer", "", nil, nil, nil, []string{"/usr/bin/true"}); err == nil || len(e.started) != 0 {
		t.Errorf("deployment, update unreadable: %v, started %v", err, e.started)
	}

	// Once it has ended (its unit stays loaded), everything runs again.
	e = newUpdateEnv(t)
	e.units[update] = "active"
	if _, err := e.ops.exclusive(ctx, "tank", op); err != nil || ran != 1 {
		t.Errorf("pool operation after the update: %v, ran %d", err, ran)
	}
	if err := e.ops.startJob(ctx, "app-portainer", "", nil, nil, nil, []string{"/usr/bin/true"}); err != nil || len(e.started) != 1 {
		t.Errorf("deployment after the update: %v, started %v", err, e.started)
	}
	// And the update now waits for that deployment.
	args, _ := json.Marshal(UpdateStartArgs{Action: updates.ActionSystem})
	if _, err := e.ops.Dispatch(ctx, Request{Op: OpUpdateStart, Args: args}); err == nil || err.Code != CodeSystemBusy {
		t.Errorf("update during the deployment: %v", err)
	}
}

// What the update starts from is read by the helper at the start, not taken
// from a reading that may be an hour old.
func TestUpdateStartTellsTheVersionItStartsFrom(t *testing.T) {
	for _, action := range []string{updates.ActionNasBuster, updates.ActionSystem} {
		e := newUpdateEnv(t)
		args, _ := json.Marshal(UpdateStartArgs{Action: action})
		res, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateStart, Args: args})
		if err != nil {
			t.Fatal(err)
		}
		if got := res.(UpdateStarted); !got.Started || got.Installed != "0.1.2" {
			t.Errorf("%s: %+v", action, got)
		}
	}
}

// The release notes come from a package: a plain file of bounded size, read
// without leaving the folder the package was unpacked in.
func TestReadFileInNeverLeavesItsFolder(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	write := func(p, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "usr/share/doc/nasbuster/NEWS"), "## 0.1.3\n")
	write(filepath.Join(root, "big"), strings.Repeat("x", 65))
	write(outside, "root:secret")
	if err := os.MkdirAll(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := OSFiles{}
	if b, err := files.ReadFileIn(root, "usr/share/doc/nasbuster/NEWS", 64); err != nil || string(b) != "## 0.1.3\n" {
		t.Errorf("plain file: %q, %v", b, err)
	}
	if _, err := files.ReadFileIn(root, "missing", 64); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	if b, err := files.ReadFileIn(root, "big", 64); err == nil {
		t.Errorf("a file over the limit was read: %d bytes", len(b))
	}
	if b, err := files.ReadFileIn(root, "big", 65); err != nil || len(b) != 65 {
		t.Errorf("a file at the limit: %d bytes, %v", len(b), err)
	}
	if _, err := files.ReadFileIn(root, "dir", 64); err == nil {
		t.Error("a folder was read as a file")
	}
	if _, err := files.ReadFileIn(root, "../"+filepath.Base(filepath.Dir(outside))+"/secret", 64); err == nil {
		t.Error("a path that leaves the folder was read")
	}
	// Links need a privilege on Windows: skipped there without it.
	if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	if b, err := files.ReadFileIn(root, "out", 64); err == nil {
		t.Errorf("a link out of the folder was followed: %q", b)
	}
	if err := os.Symlink("usr/share/doc/nasbuster/NEWS", filepath.Join(root, "in")); err != nil {
		t.Fatal(err)
	}
	if b, err := files.ReadFileIn(root, "in", 64); err == nil {
		t.Errorf("a link was followed: %q", b)
	}
}

func TestUpdateNotesRefuseOversizedNotes(t *testing.T) {
	e := newUpdateEnv(t)
	e.news = "## 0.1.3\n" + strings.Repeat("x", maxNewsFile)
	e.files.WriteFile(updateNotesDir+"/nasbuster_0.1.3_arm64.deb", []byte("deb"), 0o644)
	e.units[apps.JobUnit(apps.UpdateNotesJob)] = "active"
	args, _ := json.Marshal(UpdateNotesArgs{Version: "0.1.3"})
	if res, err := e.ops.Dispatch(context.Background(), Request{Op: OpUpdateNotes, Args: args}); err == nil || err.Code != CodeFailed {
		t.Fatalf("oversized notes: %+v, %v", res, err)
	}
	if left := slices.DeleteFunc(e.files.Paths(), func(p string) bool { return !strings.HasPrefix(p, updateNotesDir+"/") }); len(left) != 0 {
		t.Errorf("left in the notes folder: %v", left)
	}
}

// Every operation of the protocol says what it does during an update (R33):
// a new one that nobody classified makes this test fail.
func TestEveryOperationHasAnUpdateRule(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "protocol.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ops := map[string]bool{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Op") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("%s is not a plain string", name.Name)
				}
				op, _ := strconv.Unquote(lit.Value)
				ops[op] = true
				if _, ok := duringUpdate[op]; !ok {
					t.Errorf("%s (%s) has no rule during an update", name.Name, op)
				}
			}
		}
	}
	if len(ops) < 60 {
		t.Fatalf("only %d operations found in protocol.go", len(ops))
	}
	for op := range duringUpdate {
		if !ops[op] {
			t.Errorf("rule for %q, which is no operation", op)
		}
	}
}

// What an update would cut is refused while one installs, whatever its
// arguments (R33): the package's postinst stops this helper.
func TestWhatAnUpdateWouldCutIsRefusedDuringOne(t *testing.T) {
	ctx := context.Background()
	e := newUpdateEnv(t)
	e.units[apps.JobUnit(apps.UpdateJob)] = "activating"
	before := len(e.run.Calls())
	// The ones R33 named, and an operation nobody classified.
	for _, op := range []string{OpPoolCreate, OpDiskWipe, OpConfigRestore, OpShareDelete, OpUserCreate, OpAppRemove, "exec"} {
		if updateRuleOf(op) != duringUpdateRefused {
			t.Errorf("%s: rule %d", op, updateRuleOf(op))
		}
	}
	for op, rule := range duringUpdate {
		if rule != duringUpdateRefused {
			continue
		}
		if _, err := e.ops.Dispatch(ctx, Request{Op: op}); err == nil || err.Code != CodeUpdating {
			t.Errorf("%s during an update: %v", op, err)
		}
	}
	if _, err := e.ops.Dispatch(ctx, Request{Op: "exec"}); err == nil || err.Code != CodeUpdating {
		t.Errorf("unknown operation during an update: %v", err)
	}
	// Destroying and importing a pool go through exclusive.
	for _, op := range []string{OpPoolDestroy, OpPoolImport} {
		if _, err := e.ops.Dispatch(ctx, Request{Op: op, Args: json.RawMessage(`{"name":"tank"}`)}); err == nil || err.Code != CodeUpdating {
			t.Errorf("%s during an update: %v", op, err)
		}
	}
	for _, c := range e.run.Calls()[before:] {
		if c[0] != "systemctl" && c[0] != "journalctl" {
			t.Errorf("ran during an update: %v", c)
		}
	}
	if left := e.ops.running.list(); len(left) != 0 {
		t.Errorf("refused operations still counted: %v", left)
	}
	// Reading goes on.
	if _, err := e.ops.Dispatch(ctx, Request{Op: OpPing}); err != nil {
		t.Errorf("ping during an update: %v", err)
	}
}

// And the other way round: an update or a restart waits for such an
// operation under way, and names it.
func TestAnUpdateWaitsForAnOperationUnderWay(t *testing.T) {
	ctx := context.Background()
	e := newUpdateEnv(t)
	args, _ := json.Marshal(UpdateStartArgs{Action: updates.ActionSystem})
	inside := func() (any, *Error) {
		for _, req := range []Request{{Op: OpUpdateStart, Args: args}, {Op: OpReboot}} {
			_, err := e.ops.Dispatch(ctx, req)
			if err == nil || err.Code != CodeSystemBusy {
				t.Errorf("%s while a pool is created: %v", req.Op, err)
				continue
			}
			if ops, _ := err.Params["ops"].([]string); !slices.Equal(ops, []string{OpPoolCreate}) {
				t.Errorf("%s: params %v", req.Op, err.Params)
			}
		}
		return nil, errorf(CodeFailed, "the creation failed")
	}
	if _, err := e.ops.notDuringUpdate(ctx, OpPoolCreate, inside); err == nil || err.Code != CodeFailed {
		t.Fatalf("operation: %v", err)
	}
	if left := e.ops.running.list(); len(left) != 0 {
		t.Fatalf("still counted after it failed: %v", left)
	}
	// Once it has ended, the update starts.
	if _, err := e.ops.Dispatch(ctx, Request{Op: OpUpdateStart, Args: args}); err != nil {
		t.Errorf("update after the operation: %v", err)
	}
}
