// SPDX-License-Identifier: AGPL-3.0-or-later
// Docker is installed but does not run. When the pool that holds its data is mounted, offer to
// start it: after a pool repair nothing else does, and a mirror mounted in degraded mode does not
// even come back by itself at the next boot. POST /api/v1/apps/engine/start; the server refuses
// unless that pool is mounted. Otherwise the notice points to Storage, where the pool is fixed.
import { Play } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Link } from 'wouter'
import { startEngine } from '../../api/endpoints'
import type { EngineStatus, Pool } from '../../api/types'
import { cn } from '../../lib/cn'
import { useErrorMessage } from '../../lib/messages'
import { Button } from '../Button'
import { Icon } from '../Icon'
import { Notice } from '../Notice'

interface EngineDownProps {
  engine: EngineStatus
  pools: Pool[]
  /** The start was asked for and Docker is not up yet: the page polls until it shows. */
  starting: boolean
  /** Docker was asked to start; `running` is false while it is still starting. */
  onStarted: (running: boolean) => void
  /** In the onboarding, Storage is out of reach: no link to it, and a body that says to go on. */
  inSetup?: boolean
  className?: string
}

export function EngineDown({ engine, pools, starting, onStarted, inSetup = false, className }: EngineDownProps) {
  const { t } = useTranslation()
  const errorMessage = useErrorMessage()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<unknown>(null)
  const mounted = engine.pool !== '' && pools.some((pool) => pool.name === engine.pool && pool.status?.mounted === true)

  // The button leaves when Docker is still starting: the focus goes to the notice that replaces it.
  const startingRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (starting) startingRef.current?.focus()
  }, [starting])
  // A busy button is disabled and loses the focus: after a failure it goes to the error.
  const errorRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (error !== null) errorRef.current?.focus()
  }, [error])

  const start = async () => {
    setBusy(true)
    setError(null)
    try {
      const res = await startEngine()
      onStarted(res.active)
    } catch (e) {
      setError(e)
    } finally {
      setBusy(false)
    }
  }

  if (starting) {
    return (
      <div ref={startingRef} tabIndex={-1} className={className}>
        <Notice status="info" title={t('apps.engine.stillStartingTitle')}>
          {t('apps.engine.stillStartingBody')}
        </Notice>
      </div>
    )
  }
  return (
    <div className={cn('flex flex-col gap-4', className)}>
      <Notice
        status="warn"
        title={t('apps.engine.downTitle')}
        actions={
          mounted ? (
            <Button variant="secondary" size="sm" icon={<Icon icon={Play} />} busy={busy} onClick={() => void start()}>
              {busy ? t('apps.engine.starting') : t('apps.engine.start')}
            </Button>
          ) : inSetup ? undefined : (
            <Link
              href="/storage"
              className="inline-flex min-h-11 items-center text-foreground underline decoration-border-hover underline-offset-4 hover:decoration-accent"
            >
              {t('nav.storage')}
            </Link>
          )
        }
      >
        {mounted
          ? t('apps.engine.downBodyMounted', { pool: engine.pool })
          : engine.pool
            ? t(inSetup ? 'apps.engine.downBodySetup' : 'apps.engine.downBody', { pool: engine.pool })
            : t('apps.engine.downBodyNoPool')}
      </Notice>
      {error !== null && (
        <div ref={errorRef} tabIndex={-1}>
          <Notice status="crit" assertive>
            {errorMessage(error)}
          </Notice>
        </div>
      )}
    </div>
  )
}
