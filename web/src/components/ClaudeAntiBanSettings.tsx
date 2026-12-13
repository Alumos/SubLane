import { useState, type FormEvent } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { LoaderCircle, RefreshCw, ShieldCheck } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import {
  fetchClaudeAntiBan,
  runClaudeEgressCheck,
  saveClaudeAntiBan,
  type ClaudeAntiBanConfig,
} from '@/lib/claudeAntiBan'
import { Button } from './ui/Button'
import { Input } from './ui/Input'

const selectClass =
  'h-9 w-full rounded-md border border-input bg-background px-3 text-sm focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 disabled:opacity-50'

function parseRegions(raw: string): string[] {
  return raw
    .split(/[,\uFF0C\s]+/)
    .map((s) => s.trim().toUpperCase())
    .filter(Boolean)
}

export function ClaudeAntiBanSettings({ userID }: { userID: number }) {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const queryKey = ['settings', 'claude-antiban', userID] as const
  const query = useQuery({
    queryKey,
    queryFn: fetchClaudeAntiBan,
  })
  const [draft, setDraft] = useState<ClaudeAntiBanConfig | null>(null)
  const [allowedText, setAllowedText] = useState<string | null>(null)
  const [blockedText, setBlockedText] = useState<string | null>(null)

  const config = draft ?? query.data?.config
  const egressMap = query.data?.egress ?? {}

  const save = useMutation({
    mutationFn: saveClaudeAntiBan,
    onSuccess: (next) => {
      queryClient.setQueryData(queryKey, next)
      setDraft(null)
      setAllowedText(null)
      setBlockedText(null)
    },
  })

  const probe = useMutation({
    mutationFn: () => runClaudeEgressCheck(),
    onSuccess: (next) => {
      queryClient.setQueryData(queryKey, next)
    },
  })

  if (!config) {
    return null
  }

  const busy = save.isPending || probe.isPending
  const allowedValue = allowedText ?? config.allowed_regions.join(',')
  const blockedValue = blockedText ?? config.blocked_regions.join(',')

  const patch = (next: Partial<ClaudeAntiBanConfig>) => {
    setDraft({ ...config, ...next })
  }

  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (busy) return
    save.mutate({
      ...config,
      allowed_regions: parseRegions(allowedValue),
      blocked_regions: parseRegions(blockedValue),
    })
  }

  const reports = Object.values(egressMap)

  return (
    <section
      aria-labelledby="claude-antiban-heading"
      className="mt-8 border-t border-border pt-8"
    >
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h2
            id="claude-antiban-heading"
            className="flex items-center gap-2 text-base font-medium"
          >
            <ShieldCheck className="size-4 text-primary" aria-hidden="true" />
            {t('claudeAntiBanTitle')}
          </h2>
          <p className="mt-1 text-sm text-muted-foreground">
            {t('claudeAntiBanDescription')}
          </p>
        </div>
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={busy}
          onClick={() => probe.mutate()}
        >
          {probe.isPending ? (
            <LoaderCircle
              className="size-4 motion-safe:animate-spin"
              aria-hidden="true"
            />
          ) : (
            <RefreshCw className="size-4" aria-hidden="true" />
          )}
          {t('claudeAntiBanCheckEgress')}
        </Button>
      </div>

      <form onSubmit={submit} className="mt-6 space-y-5" noValidate>
        <div className="grid gap-4 sm:grid-cols-2">
          <div className="space-y-1.5">
            <label htmlFor="cab-key-mode" className="text-sm font-medium">
              {t('claudeAntiBanDefaultKeyMode')}
            </label>
            <select
              id="cab-key-mode"
              value={config.default_key_mode}
              onChange={(e) =>
                patch({
                  default_key_mode: e.target
                    .value as ClaudeAntiBanConfig['default_key_mode'],
                })
              }
              disabled={busy}
              className={selectClass}
            >
              <option value="passthrough">
                {t('claudeAntiBanModePassthrough')}
              </option>
              <option value="claude_code">
                {t('claudeAntiBanModeClaudeCode')}
              </option>
            </select>
          </div>

          <div className="space-y-1.5">
            <label htmlFor="cab-stego-mode" className="text-sm font-medium">
              {t('claudeAntiBanStegoMode')}
            </label>
            <select
              id="cab-stego-mode"
              value={config.stego_mode}
              onChange={(e) =>
                patch({
                  stego_mode: e.target
                    .value as ClaudeAntiBanConfig['stego_mode'],
                })
              }
              disabled={busy}
              className={selectClass}
            >
              <option value="strip">{t('claudeAntiBanStegoStrip')}</option>
              <option value="block">{t('claudeAntiBanStegoBlock')}</option>
              <option value="log">{t('claudeAntiBanStegoLog')}</option>
              <option value="off">{t('claudeAntiBanOff')}</option>
            </select>
          </div>

          <div className="space-y-1.5">
            <label htmlFor="cab-header-mode" className="text-sm font-medium">
              {t('claudeAntiBanHeaderMode')}
            </label>
            <select
              id="cab-header-mode"
              value={config.header_mode}
              onChange={(e) =>
                patch({
                  header_mode: e.target
                    .value as ClaudeAntiBanConfig['header_mode'],
                })
              }
              disabled={busy}
              className={selectClass}
            >
              <option value="union">{t('claudeAntiBanHeaderUnion')}</option>
              <option value="canonical">
                {t('claudeAntiBanHeaderCanonical')}
              </option>
              <option value="off">{t('claudeAntiBanOff')}</option>
            </select>
          </div>

          <div className="space-y-1.5">
            <label htmlFor="cab-identity-mode" className="text-sm font-medium">
              {t('claudeAntiBanIdentityMode')}
            </label>
            <select
              id="cab-identity-mode"
              value={config.identity_mode}
              onChange={(e) =>
                patch({
                  identity_mode: e.target
                    .value as ClaudeAntiBanConfig['identity_mode'],
                })
              }
              disabled={busy}
              className={selectClass}
            >
              <option value="block">{t('claudeAntiBanStegoBlock')}</option>
              <option value="log">{t('claudeAntiBanStegoLog')}</option>
              <option value="off">{t('claudeAntiBanOff')}</option>
            </select>
          </div>

          <div className="space-y-1.5">
            <label htmlFor="cab-device-mode" className="text-sm font-medium">
              {t('claudeAntiBanDeviceMode')}
            </label>
            <select
              id="cab-device-mode"
              value={config.device_id_mode}
              onChange={(e) =>
                patch({
                  device_id_mode: e.target
                    .value as ClaudeAntiBanConfig['device_id_mode'],
                })
              }
              disabled={busy}
              className={selectClass}
            >
              <option value="per-account">
                {t('claudeAntiBanDevicePerAccount')}
              </option>
              <option value="shared">{t('claudeAntiBanDeviceShared')}</option>
            </select>
          </div>

          <div className="space-y-1.5">
            <label htmlFor="cab-userid-mode" className="text-sm font-medium">
              {t('claudeAntiBanRewriteUserID')}
            </label>
            <select
              id="cab-userid-mode"
              value={config.rewrite_user_id}
              onChange={(e) =>
                patch({
                  rewrite_user_id: e.target
                    .value as ClaudeAntiBanConfig['rewrite_user_id'],
                })
              }
              disabled={busy}
              className={selectClass}
            >
              <option value="device">{t('claudeAntiBanRewriteDevice')}</option>
              <option value="full">{t('claudeAntiBanRewriteFull')}</option>
              <option value="off">{t('claudeAntiBanOff')}</option>
            </select>
          </div>

          <div className="space-y-1.5">
            <label htmlFor="cab-egress-mode" className="text-sm font-medium">
              {t('claudeAntiBanEgressMode')}
            </label>
            <select
              id="cab-egress-mode"
              value={config.egress_guard_mode}
              onChange={(e) =>
                patch({
                  egress_guard_mode: e.target
                    .value as ClaudeAntiBanConfig['egress_guard_mode'],
                })
              }
              disabled={busy}
              className={selectClass}
            >
              <option value="block">{t('claudeAntiBanStegoBlock')}</option>
              <option value="warn">{t('claudeAntiBanEgressWarn')}</option>
              <option value="off">{t('claudeAntiBanOff')}</option>
            </select>
          </div>

          <div className="space-y-1.5">
            <label htmlFor="cab-session-ttl" className="text-sm font-medium">
              {t('claudeAntiBanSessionTTL')}
            </label>
            <Input
              id="cab-session-ttl"
              type="number"
              min={0}
              max={2592000}
              value={config.session_id_ttl_sec}
              onChange={(e) =>
                patch({
                  session_id_ttl_sec: Math.max(0, Number(e.target.value) || 0),
                })
              }
              disabled={busy}
            />
          </div>

          <div className="space-y-1.5">
            <label
              htmlFor="cab-allowed-regions"
              className="text-sm font-medium"
            >
              {t('claudeAntiBanAllowedRegions')}
            </label>
            <Input
              id="cab-allowed-regions"
              value={allowedValue}
              onChange={(e) => setAllowedText(e.target.value)}
              placeholder="US,JP,SG"
              disabled={busy}
            />
            <p className="text-xs text-muted-foreground">
              {t('claudeAntiBanAllowedRegionsHint')}
            </p>
          </div>

          <div className="space-y-1.5">
            <label
              htmlFor="cab-blocked-regions"
              className="text-sm font-medium"
            >
              {t('claudeAntiBanBlockedRegions')}
            </label>
            <Input
              id="cab-blocked-regions"
              value={blockedValue}
              onChange={(e) => setBlockedText(e.target.value)}
              placeholder="CN,RU,IR,KP,SY,CU"
              disabled={busy}
            />
          </div>
        </div>

        <div className="flex flex-wrap gap-6">
          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={config.attribution_header}
              onChange={(e) => patch({ attribution_header: e.target.checked })}
              disabled={busy}
              className="size-4 accent-primary"
            />
            <span>{t('claudeAntiBanAttribution')}</span>
          </label>
          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={config.token_auto_refresh}
              onChange={(e) => patch({ token_auto_refresh: e.target.checked })}
              disabled={busy}
              className="size-4 accent-primary"
            />
            <span>{t('claudeAntiBanKeepalive')}</span>
          </label>
        </div>

        {reports.length > 0 && (
          <div className="rounded-md border border-border p-3 text-xs">
            <p className="mb-2 font-medium text-foreground">
              {t('claudeAntiBanEgressStatus')}
            </p>
            <div className="space-y-1.5">
              {reports.map((rep) => (
                <div
                  key={rep.proxy_id || rep.proxy_key}
                  className="flex flex-wrap items-center justify-between gap-2 font-mono"
                >
                  <span className="truncate text-muted-foreground">
                    {rep.proxy_name ||
                      (rep.proxy_key === 'direct'
                        ? 'direct (VPS)'
                        : 'proxy')}{' '}
                    · {rep.observed.ip || '-'} ({rep.observed.loc || '?'}/
                    {rep.observed.colo || '?'})
                  </span>
                  <span
                    className={
                      rep.verdict === 'fatal'
                        ? 'font-semibold text-error'
                        : rep.verdict === 'warn'
                          ? 'text-warning'
                          : 'text-success'
                    }
                  >
                    {rep.verdict}
                    {rep.reason ? ` (${rep.reason})` : ''}
                  </span>
                </div>
              ))}
            </div>
          </div>
        )}

        {(save.error || probe.error) && (
          <p role="alert" className="text-sm text-error">
            {t('claudeAntiBanSaveFailed')}
          </p>
        )}
        {save.isSuccess && (
          <p role="status" className="text-sm text-muted-foreground">
            {t('claudeAntiBanSaved')}
          </p>
        )}

        <Button type="submit" disabled={busy}>
          {save.isPending && (
            <LoaderCircle
              className="size-4 motion-safe:animate-spin"
              aria-hidden="true"
            />
          )}
          {t('claudeAntiBanSave')}
        </Button>
      </form>
    </section>
  )
}
