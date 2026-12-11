// SPDX-License-Identifier: AGPL-3.0-or-later
// Polls an endpoint while enabled and while the page is visible. One request at a time
// (the next one is scheduled when the previous one settles); the last data is kept. A new
// interval takes over from the last request, without one more right away (a poll shared by
// several screens changes pace often); refresh() and a page coming back ask at once.
import { useCallback, useEffect, useRef, useState } from 'react'
import { usePageVisible } from '../lib/hooks'
import { isAbortError } from './client'

export interface PollState<T> {
  data: T | undefined
  error: unknown
  /** Polls right now instead of waiting for the next tick. */
  refresh: () => void
}

export function usePolling<T>(
  fetcher: (signal: AbortSignal) => Promise<T>,
  intervalMs: number,
  enabled = true,
): PollState<T> {
  const fetcherRef = useRef(fetcher)
  useEffect(() => {
    fetcherRef.current = fetcher
  })
  const visible = usePageVisible()
  const [epoch, setEpoch] = useState(0)
  const [state, setState] = useState<{ data: T | undefined; error: unknown }>({ data: undefined, error: undefined })
  // When the last request that came back started (0: none; one cut on its way does not
  // count, or a page would wait a whole interval for its first data), and the trigger.
  const lastAt = useRef(0)
  const lastTrigger = useRef('')
  // The request on its way, if any. A new pace cuts it: asked again at once, so a slower
  // pace never loses a reading that was coming.
  const running = useRef<AbortController | null>(null)

  useEffect(() => {
    if (!enabled || !visible) {
      lastTrigger.current = ''
      return
    }
    const controller = new AbortController()
    let timer = 0
    const tick = async () => {
      const startedAt = Date.now()
      running.current = controller
      try {
        const data = await fetcherRef.current(controller.signal)
        if (!controller.signal.aborted) {
          lastAt.current = startedAt
          setState({ data, error: undefined })
        }
      } catch (error) {
        if (controller.signal.aborted || isAbortError(error)) return
        lastAt.current = startedAt
        setState((prev) => ({ data: prev.data, error }))
      } finally {
        if (running.current === controller) running.current = null
      }
      if (!controller.signal.aborted) timer = window.setTimeout(() => void tick(), intervalMs)
    }
    // Only the interval changed: the next request comes when the new one says.
    const trigger = `${enabled}:${visible}:${epoch}`
    const onlyPace = trigger === lastTrigger.current && lastAt.current > 0 && running.current === null
    lastTrigger.current = trigger
    const wait = onlyPace ? Math.max(0, lastAt.current + intervalMs - Date.now()) : 0
    if (wait > 0) timer = window.setTimeout(() => void tick(), wait)
    else void tick()
    return () => {
      controller.abort()
      window.clearTimeout(timer)
    }
  }, [enabled, visible, intervalMs, epoch])

  const refresh = useCallback(() => setEpoch((n) => n + 1), [])
  return { ...state, refresh }
}
