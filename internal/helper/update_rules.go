// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"sort"
	"sync"
)

// updateRule says what an operation does while an update installs (ADR-0041,
// R33). The package's postinst stops this helper: an operation it cuts half
// way leaves a pool, a disk, an account, a share or an application half done.
type updateRule int

const (
	// duringUpdateFree: it only reads, or it is upkeep the daemon runs on its
	// own, in one atomic step or done again by its next pass. A cut leaves
	// nothing half done.
	duringUpdateFree updateRule = iota + 1
	// duringUpdateRefused: a change a person asked for, in several steps.
	// Refused while an update installs (409 system.updating), and an update
	// or a restart waits for it (409 system.busy, params.ops).
	duringUpdateRefused
	// duringUpdateOwn: the operation answers for itself: pool operations
	// under exclusive, Docker's start, and the update operations.
	duringUpdateOwn
)

// duringUpdate classifies every operation of the protocol. A new operation
// that is not listed here is refused during an update, and
// TestEveryOperationHasAnUpdateRule fails until it is classified.
var duringUpdate = map[string]updateRule{
	// Reads.
	OpPing:                 duringUpdateFree,
	OpDiskSmart:            duringUpdateFree,
	OpPoolStatus:           duringUpdateFree,
	OpPoolsScan:            duringUpdateFree,
	OpConfigBackups:        duringUpdateFree,
	OpImportSources:        duringUpdateFree,
	OpImportProgress:       duringUpdateFree,
	OpSMBSessions:          duringUpdateFree,
	OpMachineAccountVerify: duringUpdateFree,
	OpSnapshotList:         duringUpdateFree,
	OpEngineStatus:         duringUpdateFree,
	OpAppsStatus:           duringUpdateFree,
	OpAppJob:               duringUpdateFree,
	OpAppLogs:              duringUpdateFree,
	OpUpdateStatus:         duringUpdateFree,
	OpDiskLocate:           duringUpdateFree, // a blinking light, in a unit an update does not cut

	// Upkeep: the daemon runs them at its start (which an update causes) or
	// on its schedule. Atomic writes, single commands, or redone next time.
	OpPoolUnitsRefresh: duringUpdateFree,
	OpEngineRefresh:    duringUpdateFree,
	OpJournalPersist:   duringUpdateFree,
	OpInitramfsRefresh: duringUpdateFree, // its unit is refused by startUnit
	OpSMBApply:         duringUpdateFree,
	OpSnapshotCreate:   duringUpdateFree,
	OpSnapshotDelete:   duringUpdateFree,
	OpRecyclePurge:     duringUpdateFree,
	OpAppTrashPurge:    duringUpdateFree,
	OpConfigBackup:     duringUpdateFree,
	OpPoolClearErrors:  duringUpdateFree,
	OpPoolScrub:        duringUpdateFree, // a scrub reads, and survives an update in its unit
	OpPoolScrubCancel:  duringUpdateFree,
	OpPoolScrubResume:  duringUpdateFree,

	// What a person asks for, in several steps.
	OpSetHostname:     duringUpdateRefused,
	OpSetTimezone:     duringUpdateRefused,
	OpPoolCreate:      duringUpdateRefused,
	OpDiskWipe:        duringUpdateRefused,
	OpConfigRestore:   duringUpdateRefused,
	OpImportMount:     duringUpdateRefused,
	OpImportUnmount:   duringUpdateRefused,
	OpImportCopy:      duringUpdateRefused,
	OpUserCreate:      duringUpdateRefused,
	OpUserSetPassword: duringUpdateRefused,
	OpUserDelete:      duringUpdateRefused,
	OpShareCreate:     duringUpdateRefused,
	OpShareDelete:     duringUpdateRefused,
	OpEngineInstall:   duringUpdateRefused, // writes daemon.json before its unit
	OpEngineRemove:    duringUpdateRefused,
	OpAppDeploy:       duringUpdateRefused,
	OpAppAction:       duringUpdateRefused,
	OpAppRemove:       duringUpdateRefused,
	OpAppOrphan:       duringUpdateRefused,
	OpAppUpdate:       duringUpdateRefused,

	// They answer for themselves.
	OpPoolMountDegraded: duringUpdateOwn,
	OpPoolDestroy:       duringUpdateOwn,
	OpPoolImport:        duringUpdateOwn,
	OpPoolReplace:       duringUpdateOwn,
	OpPoolResume:        duringUpdateOwn,
	OpPoolReassemble:    duringUpdateOwn,
	OpPoolRepairParity:  duringUpdateOwn,
	OpPoolRestore:       duringUpdateOwn,
	OpEngineStart:       duringUpdateOwn,
	OpUpdateRefresh:     duringUpdateOwn,
	OpUpdateNotes:       duringUpdateOwn,
	OpUpdateStart:       duringUpdateOwn,
	OpReboot:            duringUpdateOwn,
}

// updateRuleOf gives an operation's rule; an operation nobody classified is
// refused during an update.
func updateRuleOf(op string) updateRule {
	if r, ok := duringUpdate[op]; ok {
		return r
	}
	return duringUpdateRefused
}

// opsRunning counts the operations under way that an update would cut.
type opsRunning struct {
	mu sync.Mutex
	n  map[string]int
}

func (r *opsRunning) add(op string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.n == nil {
		r.n = map[string]int{}
	}
	r.n[op]++
}

func (r *opsRunning) done(op string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.n[op]--; r.n[op] <= 0 {
		delete(r.n, op)
	}
}

func (r *opsRunning) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ops := []string{}
	for op := range r.n {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	return ops
}

// notDuringUpdate runs an operation an update would cut: never while one
// installs, and counted while it runs, so that an update or a restart waits
// for it (refuseIfBusy). The answer and the count are taken under updateMu,
// which an update holds from its checks to its start: nothing slips between.
func (o *Ops) notDuringUpdate(ctx context.Context, op string, run func() (any, *Error)) (any, *Error) {
	if err := o.updateMu.lock(ctx); err != nil {
		return nil, err
	}
	if err := o.refuseDuringUpdate(ctx); err != nil {
		o.updateMu.unlock()
		return nil, err
	}
	o.running.add(op)
	o.updateMu.unlock()
	defer o.running.done(op)
	return run()
}
