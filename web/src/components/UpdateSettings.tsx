// SPDX-License-Identifier: AGPL-3.0-or-later
// Settings → Updates (ADR-0041). The page reads what the daemon keeps (GET /system/update) and
// polls faster while something is expected to end. Three actions, each a fixed command of the
// helper: update NasBuster, update the system's packages (never a removal), finish an
// installation that was cut. Updating NasBuster restarts the daemon: the poll fails for a
// moment, the page says so, and is loaded anew once the new version answers (its own files
// changed; the header does the same on the other pages). A restart of the NAS is advised when
// a newer kernel is installed, and never done by itself.
import { Download, FlaskConical, Power, Search, Wrench } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { ApiError, NETWORK_ERROR } from '../api/client'
import { checkUpdates, demoFault, rebootNas, startUpdate } from '../api/endpoints'
import type { UpdateAction, UpdateFaultKind } from '../api/types'
import { useErrorMessage } from '../lib/messages'
import {
  UPDATE_FAST_POLL_MS,
  UPDATE_POLL_MS,
  asCheckFailure,
  asUpdateAction,
  asUpdateFailure,
  isOutage,
  replacedNasBuster,
  scheduleReload,
  systemChanges,
  updateInFlight,
} from '../lib/updates'
import { useUpdates } from '../session/UpdatesContext'
import { useFormat } from '../lib/useFormat'
import { useReadySession } from '../session/SessionContext'
import { JobLog } from './apps/JobLog'
import { Button } from './Button'
import { Icon } from './Icon'
import { InlineLoading } from './Loading'
import { Notice } from './Notice'

/** A result stays on screen until the daemon's next hourly reading of apt. */
const RESULT_SHOWN_S = 3600
/** A NAS that still answers this long after "restart" did not restart. */
const REBOOT_WAIT_MS = 5 * 60_000
/** The shortest silence that is a restart: a Pi takes longer than this to come back. */
const REBOOT_OUTAGE_MS = 8_000

const DEMO_FAULTS: readonly UpdateFaultKind[] = ['newupdate', 'cutupdate', 'failcheck', 'lockupdate', 'removeupdate']

type Confirm = 'nasbuster' | 'system' | 'reboot'

/** The buttons that open a confirmation: the focus goes back to them on "Cancel". */
const openerId = (kind: Confirm) => `upd-open-${kind}`

export function UpdateSettings() {
  const { t } = useTranslation()
  const format = useFormat()
  const errorMessage = useErrorMessage()
  const { ready } = useReadySession()
  const [fast, setFast] = useState(false)
  // Shared with the header's gear: it sees what this page sees (R38).
  const poll = useUpdates(fast ? UPDATE_FAST_POLL_MS : UPDATE_POLL_MS)
  const { refresh } = poll
  // The shared reading can be as old as the gear's pace (10 min): the page waits for one of
  // its own, asked for on arrival, before it offers a button.
  const [arrivalData] = useState(() => poll.data)
  useEffect(() => refresh(), [refresh])
  const view = poll.data === arrivalData ? undefined : poll.data

  const [confirm, setConfirm] = useState<Confirm | null>(null)
  const [cancelled, setCancelled] = useState<Confirm | null>(null)
  const [acting, setActing] = useState<string | null>(null)
  // Between an accepted request and the first reading that follows it: the page still shows
  // the state from before, and its buttons would be refused.
  const [settling, setSettling] = useState(false)
  const [error, setError] = useState<unknown>(null)
  const [rebooting, setRebooting] = useState(false)
  const [rebootFailed, setRebootFailed] = useState(false)
  const [reloading, setReloading] = useState(false)

  const inFlight = updateInFlight(view) || rebooting || reloading || settling
  useEffect(() => setFast(inFlight), [inFlight])
  useEffect(() => setSettling(false), [view, poll.error])

  const pending = view?.pending ?? null
  const last = view?.last ?? null
  const working = pending !== null || rebooting

  // An update this page saw running, that ended well with another NasBuster: the page still
  // runs the old version's files. `started` tells an update asked for from this page, whose
  // progress and result take the focus, from one that is only seen (another tab, a visit).
  const sawPending = useRef(false)
  const started = useRef(false)
  const resultRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (pending) {
      sawPending.current = true
      return
    }
    if (!sawPending.current || !last) return
    sawPending.current = false
    if (replacedNasBuster(last)) {
      setReloading(true)
      scheduleReload()
    }
    if (started.current) {
      started.current = false
      resultRef.current?.focus()
    }
  }, [pending, last])

  // A restart: the NAS stops answering for a while, then answers again, and the page loads
  // anew. A short gap is not a restart (the network, a request cut): the wait goes on. The
  // emulated Pi restarts without an outage: there the advice going away ends the wait. A NAS
  // that never stopped answering did not restart.
  const outageSince = useRef(0)
  const advised = view?.reboot.advised ?? false
  // An error already there when the restart was asked for (a failed reading of the gear,
  // kept until the next success) is not the NAS going down.
  const errorBefore = useRef<unknown>(undefined)
  useEffect(() => {
    if (rebooting) errorBefore.current = poll.error
  }, [rebooting])
  useEffect(() => {
    if (!rebooting) return
    if (poll.error !== undefined && poll.error !== errorBefore.current) {
      if (outageSince.current === 0) outageSince.current = Date.now()
      return
    }
    if (outageSince.current !== 0 && Date.now() - outageSince.current >= REBOOT_OUTAGE_MS) {
      window.location.reload()
      return
    }
    outageSince.current = 0
    if (!advised) {
      started.current = false
      setRebooting(false)
    }
  }, [rebooting, poll.error, advised, view])
  useEffect(() => {
    if (!rebooting) return
    const timer = window.setTimeout(() => {
      if (outageSince.current !== 0) return
      started.current = false
      setRebooting(false)
      setRebootFailed(true)
    }, REBOOT_WAIT_MS)
    return () => window.clearTimeout(timer)
  }, [rebooting])

  // A confirmation whose block left the page (the advice went away, the version was installed
  // from elsewhere) is not kept armed for the day the block comes back.
  const available = view?.available ?? false
  const systemCount = view ? systemChanges(view).length : 0
  useEffect(() => {
    if (!view) return
    setConfirm((kind) => {
      if (kind === 'reboot' && !advised) return null
      if (kind === 'nasbuster' && !available) return null
      if (kind === 'system' && systemCount === 0) return null
      return kind
    })
  }, [view, advised, available, systemCount])

  // The button that was clicked leaves the page: the focus follows what replaces it, and
  // comes back to it on "Cancel".
  const confirmRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (confirm !== null) confirmRef.current?.focus()
  }, [confirm])
  useEffect(() => {
    if (cancelled === null) return
    document.getElementById(openerId(cancelled))?.focus()
    setCancelled(null)
  }, [cancelled])
  const errorRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (error !== null) errorRef.current?.focus()
  }, [error])
  const progressRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (working && started.current) progressRef.current?.focus()
  }, [working])

  if (!view) {
    if (poll.error !== undefined) return <Notice status="crit">{errorMessage(poll.error)}</Notice>
    return <InlineLoading />
  }

  const run = async (name: string, call: () => Promise<unknown>) => {
    setActing(name)
    setError(null)
    setRebootFailed(false)
    try {
      await call()
      setConfirm(null)
      setSettling(true)
      refresh()
    } catch (caught) {
      setError(caught)
    } finally {
      setActing(null)
    }
  }
  const check = () => void run('check', checkUpdates)
  const start = (action: UpdateAction) =>
    void run(action, async () => {
      await startUpdate(action)
      sawPending.current = true
      started.current = true
    })
  const reboot = async () => {
    setActing('reboot')
    setError(null)
    setRebootFailed(false)
    try {
      await rebootNas()
    } catch (caught) {
      // The NAS may go down before it answers: that is the restart itself.
      if (!(caught instanceof ApiError && caught.code === NETWORK_ERROR)) {
        setError(caught)
        setActing(null)
        return
      }
    }
    outageSince.current = 0
    started.current = true
    setConfirm(null)
    setActing(null)
    setRebooting(true)
    refresh()
  }
  // Demo: the fault, then a search, as if the daily one had passed.
  const simulate = (kind: UpdateFaultKind) =>
    void run(kind, async () => {
      await demoFault(kind, '')
      await checkUpdates()
    })
  const open = (kind: Confirm) => {
    setError(null)
    setConfirm(kind)
  }
  const cancel = (kind: Confirm) => {
    setError(null)
    setConfirm(null)
    setCancelled(kind)
  }

  const system = systemChanges(view)
  const locked = working || reloading || settling || acting !== null
  const checking = view.checking || acting === 'check'
  // Nothing is installed while apt's lists are being replaced, nor before a cut installation is finished.
  const noInstall = locked || view.checking || view.interrupted
  const action = pending ? asUpdateAction(pending.action) : null
  // A result is shown while it is news: until the daemon's next reading of apt.
  const result = !working && last !== null && (!last.ok || reloading || view.readAt - last.at < RESULT_SHOWN_S) ? last : null
  const resultAction = result ? asUpdateAction(result.action) : null
  const checkFailure = view.checkError !== '' && !view.checking ? asCheckFailure(view.checkError) : null
  // "Up to date" is only said of a reading and a search that both worked.
  const current = view.readAt > 0 && view.readError === '' && checkFailure === null

  const confirmBox = (kind: Confirm, body: string, label: string, onConfirm: () => void) => (
    <div ref={confirmRef} tabIndex={-1}>
      <Notice
        status="warn"
        actions={
          <div className="flex flex-wrap gap-2">
            <Button variant="secondary" size="sm" busy={acting !== null} onClick={onConfirm}>
              {acting !== null ? t('updates.starting') : label}
            </Button>
            <Button variant="ghost" size="sm" onClick={() => cancel(kind)} disabled={acting !== null}>
              {t('common.cancel')}
            </Button>
          </div>
        }
      >
        <span className="text-foreground">{body}</span>
      </Notice>
    </div>
  )

  return (
    <div className="flex flex-col gap-6">
      <dl className="border-b border-border">
        <div className="grid gap-2 border-t border-border py-5 md:grid-cols-12 md:gap-6">
          <dt className="label-mono pt-2 text-muted-foreground md:col-span-4">{t('updates.installed')}</dt>
          <dd className="font-mono text-2xl font-semibold tracking-tight break-all md:col-span-8 md:text-3xl">
            {view.installed !== '' ? view.installed : ready.boot.version}
          </dd>
        </div>
        <div className="grid gap-2 border-t border-border py-5 md:grid-cols-12 md:gap-6">
          <dt className="label-mono pt-1 text-muted-foreground md:col-span-4">{t('updates.lastCheck')}</dt>
          <dd className="text-foreground md:col-span-8">
            {view.checkedAt > 0 ? format.dateTime(view.checkedAt) : t('updates.never')}
          </dd>
        </div>
      </dl>

      <div>
        <Button variant="secondary" size="sm" icon={<Icon icon={Search} />} busy={checking} disabled={locked} onClick={check}>
          {checking ? t('updates.checking') : t('updates.check')}
        </Button>
      </div>

      {/* The NAS stopped answering while nothing was under way: what follows is its last known state. */}
      {poll.error !== undefined && !working && <Notice status="warn">{errorMessage(poll.error)}</Notice>}

      {checkFailure && (
        <Notice status="warn" title={t(`updates.checkFailedTitle.${checkFailure}`)}>
          <div className="flex flex-col gap-3">
            <p className="max-w-2xl">{t(`updates.checkFailedBody.${checkFailure}`)}</p>
            <JobLog lines={view.checkLog} label={t('updates.checkLogLabel')} />
          </div>
        </Notice>
      )}

      {view.readError !== '' && !working && <Notice status="warn">{t('updates.readError')}</Notice>}

      {working && (
        <div ref={progressRef} tabIndex={-1} className="flex flex-col gap-3">
          {rebooting ? (
            <Notice status="info" title={t('updates.rebooting')} />
          ) : poll.error !== undefined ? (
            // Only an outage is the daemon being replaced; anything else is said as it is.
            isOutage(poll.error) ? (
              <Notice status="info" title={t('updates.reconnecting')} />
            ) : (
              <Notice status="warn">{errorMessage(poll.error)}</Notice>
            )
          ) : (
            action && (
              <>
                <Notice status="info" title={t(`updates.pendingTitle.${action}`)}>
                  {t('updates.pendingBody')}
                </Notice>
                <JobLog lines={view.job.log} label={t('updates.logLabel')} />
              </>
            )
          )}
        </div>
      )}

      {rebootFailed && !working && <Notice status="warn">{t('updates.rebootTimeout')}</Notice>}

      <div ref={resultRef} tabIndex={-1} className="empty:hidden">
        {result && resultAction && result.ok && (
          <Notice
            status="ok"
            title={t(`updates.done.${resultAction}`, { version: result.to })}
            actions={
              reloading ? (
                <Button variant="ghost" size="sm" className="-ml-3" onClick={() => window.location.reload()}>
                  {t('updates.reload')}
                </Button>
              ) : undefined
            }
          >
            {reloading ? t('updates.reloading') : undefined}
          </Notice>
        )}
        {result && !result.ok && (
          <Notice
            status={result.failure === 'unread' ? 'warn' : 'crit'}
            title={t(result.failure === 'unread' ? 'updates.unreadTitle' : 'updates.failedTitle')}
          >
            <div className="flex flex-col gap-3">
              <p className="max-w-2xl">{t(`updates.failed.${asUpdateFailure(result.failure)}`)}</p>
              <p className="font-mono text-xs">{format.dateTime(result.at)}</p>
              <JobLog lines={view.job.log} label={t('updates.logLabel')} />
            </div>
          </Notice>
        )}
      </div>

      {view.interrupted && !working && (
        <Notice
          status="warn"
          title={t('updates.interruptedTitle')}
          actions={
            <Button
              variant="secondary"
              size="sm"
              icon={<Icon icon={Wrench} />}
              busy={acting === 'configure'}
              disabled={locked || view.busy}
              onClick={() => start('configure')}
            >
              {acting === 'configure' ? t('updates.starting') : t('updates.finish')}
            </Button>
          }
        >
          {t('updates.interruptedBody')}
        </Notice>
      )}

      {view.busy && !working && <Notice status="info">{t('updates.busy')}</Notice>}

      {view.reboot.advised &&
        !working &&
        (confirm === 'reboot' ? (
          confirmBox('reboot', t('updates.rebootConfirmBody'), t('updates.rebootConfirm'), () => void reboot())
        ) : (
          <Notice
            status="info"
            title={t('updates.rebootTitle')}
            actions={
              <Button
                id={openerId('reboot')}
                variant="secondary"
                size="sm"
                icon={<Icon icon={Power} />}
                // A restart would cut the package tool at work: the server refuses it too.
                disabled={locked || view.busy}
                onClick={() => open('reboot')}
              >
                {t('updates.reboot')}
              </Button>
            }
          >
            {t('updates.rebootBody', { newest: view.reboot.newest, running: view.reboot.running })}
          </Notice>
        ))}

      {view.available && !working && (
        <section aria-labelledby="upd-nasbuster" className="flex flex-col gap-4 border border-border p-6 md:p-8">
          <h3 id="upd-nasbuster" className="text-2xl font-semibold tracking-tight md:text-3xl">
            {t('updates.availableTitle', { version: view.candidate })}
          </h3>
          {view.notes.state === 'fetching' && <InlineLoading label={t('updates.notesFetching')} />}
          {view.notes.state === 'failed' && <p className="max-w-2xl text-sm text-muted-foreground">{t('updates.notesFailed')}</p>}
          {view.notes.state === 'done' &&
            (view.notes.text.trim() === '' ? (
              <p className="text-sm text-muted-foreground">{t('updates.notesEmpty')}</p>
            ) : (
              <pre
                // Focusable so the keyboard can scroll it.
                tabIndex={0}
                role="region"
                aria-label={t('updates.notesLabel', { version: view.candidate })}
                className="max-h-80 max-w-full overflow-auto border border-border bg-muted px-4 py-3 font-mono text-xs leading-relaxed whitespace-pre-wrap text-foreground md:text-sm"
              >
                {view.notes.text}
              </pre>
            ))}
          {confirm === 'nasbuster' ? (
            confirmBox('nasbuster', t('updates.installConfirmBody'), t('updates.confirm'), () => start('nasbuster'))
          ) : (
            <div>
              <Button
                id={openerId('nasbuster')}
                variant="secondary"
                size="sm"
                icon={<Icon icon={Download} />}
                disabled={noInstall}
                onClick={() => open('nasbuster')}
              >
                {t('updates.install')}
              </Button>
            </div>
          )}
        </section>
      )}

      {!view.available && !view.interrupted && !working && current && (
        <Notice status={view.installed !== '' ? 'ok' : 'info'}>
          <span className="text-foreground">{view.installed !== '' ? t('updates.upToDate') : t('updates.notPackaged')}</span>
        </Notice>
      )}
      {view.readAt === 0 && view.readError === '' && !working && <InlineLoading label={t('updates.checking')} />}

      {system.length > 0 && !working && (
        <section aria-labelledby="upd-system" className="flex flex-col gap-4 border border-border p-6 md:p-8">
          <h3 id="upd-system" className="text-2xl font-semibold tracking-tight md:text-3xl">
            {t('updates.systemTitle', { count: system.length })}
          </h3>
          <p className="max-w-2xl text-muted-foreground">
            {t('updates.systemBody')}
            {view.available && ` ${t('updates.systemWithNasBuster', { version: view.candidate })}`}
          </p>
          <details>
            <summary className="inline-flex min-h-11 cursor-pointer items-center text-sm font-semibold tracking-wider text-muted-foreground uppercase hover:text-foreground">
              {t('updates.systemShow')}
            </summary>
            <ul
              // Focusable so the keyboard can scroll it.
              tabIndex={0}
              aria-labelledby="upd-system"
              className="mt-2 max-h-80 overflow-auto border border-border font-mono text-xs"
            >
              {system.map((change) => (
                <li
                  key={change.name}
                  className="flex flex-wrap justify-between gap-x-6 gap-y-1 border-t border-border px-4 py-2 first:border-t-0"
                >
                  <span className="break-all text-foreground">{change.name}</span>
                  <span className="break-all text-muted-foreground">
                    {change.from !== '' ? change.from : t('updates.systemNew')} → {change.to}
                  </span>
                </li>
              ))}
            </ul>
          </details>
          {confirm === 'system' ? (
            confirmBox('system', t('updates.systemConfirmBody'), t('updates.confirm'), () => start('system'))
          ) : (
            <div>
              <Button
                id={openerId('system')}
                variant="secondary"
                size="sm"
                icon={<Icon icon={Download} />}
                disabled={noInstall}
                onClick={() => open('system')}
              >
                {t('updates.systemInstall')}
              </Button>
            </div>
          )}
        </section>
      )}

      {view.keptBack.length > 0 && !working && (
        <Notice status="info" title={t('updates.keptTitle', { count: view.keptBack.length })}>
          {view.blocking.length > 0
            ? t('updates.keptBody', { packages: view.keptBack.join(', '), blocking: view.blocking.join(', ') })
            : t('updates.keptBodyUnknown', { packages: view.keptBack.join(', ') })}
        </Notice>
      )}

      {error !== null && (
        <div ref={errorRef} tabIndex={-1}>
          <Notice status="crit" assertive>
            <span className="text-foreground">{errorMessage(error)}</span>
          </Notice>
        </div>
      )}

      {ready.boot.demo && (
        <section aria-labelledby="upd-demo" className="mt-6 flex flex-col gap-4 border border-dashed border-border-hover p-6 md:p-8">
          <h3 id="upd-demo" className="label-mono flex items-center gap-2 text-muted-foreground">
            <Icon icon={FlaskConical} />
            {t('updates.demo.title')}
          </h3>
          <p className="text-sm text-muted-foreground">{t('updates.demo.hint')}</p>
          <div className="flex flex-wrap gap-2">
            {DEMO_FAULTS.map((kind) => (
              <Button key={kind} variant="ghost" size="sm" busy={acting === kind} disabled={locked} onClick={() => simulate(kind)}>
                {t(`updates.demo.${kind}`)}
              </Button>
            ))}
          </div>
        </section>
      )}
    </div>
  )
}
