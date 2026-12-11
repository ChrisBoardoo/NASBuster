// SPDX-License-Identifier: AGPL-3.0-or-later
// The state of the updates (ADR-0041), shared by the header's gear and Settings → Updates: one
// request polls GET /system/update, as often as the most demanding of them asks (R38). Both see
// the same reading, so the gear follows what the page does without being told.
import { type ReactNode, createContext, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react'
import { getUpdate } from '../api/endpoints'
import type { UpdateView } from '../api/types'
import { type PollState, usePolling } from '../api/usePolling'
import { UPDATE_BADGE_POLL_MS } from '../lib/updates'

interface UpdatesApi extends PollState<UpdateView> {
  /** Asks for a reading every `ms` at least, until the returned function is called. */
  want: (ms: number) => () => void
}

const UpdatesContext = createContext<UpdatesApi | null>(null)

export function UpdatesProvider({ children }: { children: ReactNode }) {
  const [wants, setWants] = useState<readonly { id: number; ms: number }[]>([])
  const nextId = useRef(0)
  const want = useCallback((ms: number) => {
    nextId.current += 1
    const id = nextId.current
    setWants((all) => [...all, { id, ms }])
    return () => setWants((all) => all.filter((w) => w.id !== id))
  }, [])
  const interval = wants.reduce((min, w) => Math.min(min, w.ms), UPDATE_BADGE_POLL_MS)
  const poll = usePolling((signal) => getUpdate({ signal }), interval)
  const { data, error, refresh } = poll

  const api = useMemo<UpdatesApi>(() => ({ data, error, refresh, want }), [data, error, refresh, want])
  return <UpdatesContext.Provider value={api}>{children}</UpdatesContext.Provider>
}

/** The shared reading of GET /system/update, read again every `intervalMs` at least while the caller is mounted. */
export function useUpdates(intervalMs: number): PollState<UpdateView> {
  const context = useContext(UpdatesContext)
  if (!context) throw new Error('useUpdates must be used inside <UpdatesProvider>')
  const { want } = context
  useEffect(() => want(intervalMs), [want, intervalMs])
  return context
}
