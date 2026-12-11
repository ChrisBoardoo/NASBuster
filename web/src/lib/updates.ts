// SPDX-License-Identifier: AGPL-3.0-or-later
// Pure helpers for updates (ADR-0041), shared by Settings → Updates and the header's mark.
import { ApiError, NETWORK_ERROR } from '../api/client'
import type { UpdateAction, UpdateChange, UpdateView } from '../api/types'

/** While nothing is expected to end: the daemon itself reads apt once an hour. */
export const UPDATE_POLL_MS = 30_000
/** While an update, a search or a restart is under way. */
export const UPDATE_FAST_POLL_MS = 2_000
/** The header's mark: a new version is told within ten minutes of the daemon learning of it. */
export const UPDATE_BADGE_POLL_MS = 10 * 60_000
/** The header, while an update runs: it reloads the page when NasBuster replaced itself. */
export const UPDATE_WATCH_POLL_MS = 5_000
/** The new version answers: leave its last words on screen a moment, then load its files. */
const RELOAD_MS = 4_000

/** NasBuster's own package, as apt names it. */
export const NASBUSTER_PACKAGE = 'nasbuster'

const ACTIONS: readonly string[] = ['nasbuster', 'system', 'configure'] satisfies readonly UpdateAction[]

/** The server's action as one the catalog has words for. */
export const asUpdateAction = (value: string): UpdateAction => (ACTIONS.includes(value) ? (value as UpdateAction) : 'system')

/** unread: the daemon could not read how it ended for half an hour, and gave the page back. */
export type UpdateFailure = 'locked' | 'interrupted' | 'removal' | 'unread' | 'unknown'
const FAILURES: readonly string[] = ['locked', 'interrupted', 'removal', 'unread']

export const asUpdateFailure = (value: string): UpdateFailure => (FAILURES.includes(value) ? (value as UpdateFailure) : 'unknown')

export type CheckFailure = 'signature' | 'unreachable' | 'other'
const CHECK_FAILURES: readonly string[] = ['signature', 'unreachable']

export const asCheckFailure = (value: string): CheckFailure => (CHECK_FAILURES.includes(value) ? (value as CheckFailure) : 'other')

/** The system's packages: what apt would upgrade, without NasBuster's own (it has its block). */
export const systemChanges = (view: UpdateView): UpdateChange[] => view.changes.filter((change) => change.name !== NASBUSTER_PACKAGE)

/** What the header marks: a new NasBuster, or an installation to finish. */
export const needsUpdateAttention = (view: UpdateView | undefined): boolean => view !== undefined && (view.available || view.interrupted)

/** Something is expected to end soon: poll fast. */
export const updateInFlight = (view: UpdateView | undefined): boolean =>
  view !== undefined && (view.pending !== null || view.checking || view.notes.state === 'fetching')

/** An update that ended well with another NasBuster: this page still runs the old version's files. */
export const replacedNasBuster = (last: UpdateView['last']): boolean => last !== null && last.ok && last.to !== last.from

let reloadTimer = 0

/**
 * Loads the new version's files, once, a moment from now. Asked by whoever sees the update
 * end: Settings → Updates, or the header when the user went to another page meanwhile (the
 * other pages' files are named after the old version and are gone from the NAS).
 */
export function scheduleReload(): void {
  if (reloadTimer === 0) reloadTimer = window.setTimeout(() => window.location.reload(), RELOAD_MS)
}

/** The NAS does not answer, or answers that it is not ready: what a restart looks like. */
export const isOutage = (error: unknown): boolean =>
  error instanceof ApiError && (error.code === NETWORK_ERROR || error.status === 502 || error.status === 503 || error.status === 504)

