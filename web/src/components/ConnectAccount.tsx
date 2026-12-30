import { useEffect, useRef, useState, type FormEvent } from 'react'
import { useMutation, useQuery } from '@tanstack/react-query'
import { ArrowUpRight, Check, Copy, LoaderCircle, Upload } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import {
  accountErrorCodeKey,
  accountErrorKey,
  beginAuthorization,
  cancelAuthorization,
  completeAuthorization,
  importAccount,
  importAccountBatch,
  type Account,
  type BatchImportResponse,
  type SubscriptionProvider as Provider,
  subscriptionProviders as providers,
  providerLabels,
  callbackURLs,
} from '@/lib/accounts'
import {
  mergeImportFiles,
  parseImportPayload,
  type PreviewImportItem,
} from '@/lib/import-parser'
import { DeviceAuthorization } from './DeviceAuthorization'
import { ProviderLogo } from './ProviderLogo'
import { ProxyPicker } from './ProxyPicker'
import { Status } from './Status'
import { proxyOptions } from '@/lib/proxies'
import { Button } from './ui/Button'
import { Input } from './ui/Input'
import { Textarea } from './ui/Textarea'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from './ui/Dialog'

const MAX_IMPORT_BYTES = 2 * 1024 * 1024

type Props = {
  ultraEnabled: boolean
  account?: Account
  onClose: () => void
  onCreated: () => Promise<void>
  restoreFocus: () => void
}

export function ConnectAccount({
  ultraEnabled,
  account,
  onClose,
  onCreated,
  restoreFocus,
}: Props) {
  const { t } = useTranslation()
  const choices = providers.filter(
    (id) => id !== 'google-ultra' || ultraEnabled,
  )
  const [provider, setProvider] = useState<Provider>(
    account?.provider ?? 'codex',
  )
  const canImport = provider !== 'copilot' && provider !== 'google-ultra'
  const [method, setMethod] = useState<'oauth' | 'import'>('oauth')
  const [name, setName] = useState(account?.name ?? '')
  const [proxyID, setProxyID] = useState(account?.proxy_id ?? '')
  const proxies = useQuery({ ...proxyOptions, enabled: !account })
  const [authJSON, setAuthJSON] = useState('')
  const [previewItems, setPreviewItems] = useState<PreviewImportItem[]>([])
  const [isBatchMode, setIsBatchMode] = useState(false)
  const [batchResult, setBatchResult] = useState<BatchImportResponse | null>(
    null,
  )
  const [callback, setCallback] = useState('')
  const [error, setError] = useState<
    'name' | 'json' | 'file' | 'size' | 'copy' | 'limit' | 'selection' | null
  >(null)
  const [copied, setCopied] = useState(false)
  const fileInput = useRef<HTMLInputElement>(null)
  const authorizationLink = useRef<HTMLAnchorElement>(null)
  const pendingState = useRef<string | undefined>(undefined)
  const begin = useMutation({
    mutationFn: beginAuthorization,
    gcTime: 0,
    onSuccess: (value) => {
      pendingState.current = value.state
    },
  })
  const imported = useMutation({
    mutationFn: importAccount,
    gcTime: 0,
    onSuccess: async () => {
      setAuthJSON('')
      setPreviewItems([])
      await onCreated()
      onClose()
    },
  })
  const importedBatch = useMutation({
    mutationFn: importAccountBatch,
    gcTime: 0,
    onSuccess: async (result) => {
      setAuthJSON('')
      setPreviewItems([])
      setIsBatchMode(false)
      await onCreated()
      if (result.failed === 0 && result.skipped === 0) {
        onClose()
      } else {
        setBatchResult(result)
      }
    },
  })
  const finish = useMutation({
    mutationFn: completeAuthorization,
    gcTime: 0,
    onSuccess: async () => {
      pendingState.current = undefined
      setCallback('')
      await onCreated()
      onClose()
    },
  })
  const busy =
    begin.isPending ||
    imported.isPending ||
    importedBatch.isPending ||
    finish.isPending
  useEffect(() => {
    if (begin.data) authorizationLink.current?.focus()
  }, [begin.data])
  useEffect(
    () => () => {
      // Closing the form releases credentials. Server expiry remains the fallback if cancellation cannot reach it.
      if (pendingState.current)
        cancelAuthorization(pendingState.current).catch(() => undefined)
    },
    [],
  )
  const close = () => {
    if (!busy) onClose()
  }
  const syncSingleTextPreview = (value: string, currentProvider: Provider) => {
    setBatchResult(null)
    if (!value.trim()) {
      setPreviewItems([])
      setIsBatchMode(false)
      return
    }
    const parsed = parseImportPayload(value, currentProvider)
    if (parsed.error) {
      setPreviewItems([])
      setIsBatchMode(false)
      return
    }
    if (account) {
      setPreviewItems(parsed.isBatch ? [] : parsed.items)
      setIsBatchMode(false)
      return
    }
    setPreviewItems(parsed.items)
    setIsBatchMode(parsed.isBatch)
    if (!parsed.isBatch && parsed.items.length === 1) {
      const only = parsed.items[0]
      if (!name.trim() && only.name) {
        setName(only.name)
      }
      if (only.providerDetected && only.provider !== currentProvider) {
        setProvider(only.provider)
      }
    }
  }
  const start = () => {
    setError(null)
    const value = name.trim()
    const characters = Array.from(value)
    if (
      characters.length < 1 ||
      characters.length > 64 ||
      characters.some(
        (character) =>
          character.charCodeAt(0) < 32 || character.charCodeAt(0) === 127,
      )
    ) {
      setError('name')
      return
    }
    finish.reset()
    setCallback('')
    setCopied(false)
    begin.mutate({
      provider,
      name: value,
      replace_id: account?.id,
      proxy_id: proxyID || undefined,
    })
  }
  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (busy) return
    setError(null)
    if (method === 'oauth') {
      if (begin.data?.user_code) return
      if (begin.data)
        finish.mutate({
          state: begin.data.state,
          callback_url: callback.trim(),
        })
      else start()
      return
    }
    if (!account && isBatchMode && previewItems.length > 0) {
      const selected = previewItems.filter(
        (item) => item.selected && !item.unsupportedReason,
      )
      if (selected.length === 0) {
        setError('selection')
        return
      }
      importedBatch.mutate({
        provider,
        proxy_id: proxyID || undefined,
        items: selected.map((item) => ({
          name: item.name || undefined,
          provider: item.provider,
          auth_json: item.raw,
        })),
      })
      return
    }
    if (new TextEncoder().encode(authJSON).length > MAX_IMPORT_BYTES) {
      setError('size')
      return
    }
    const parsed = parseImportPayload(authJSON, provider)
    if (parsed.error === 'limit') {
      setError('limit')
      return
    }
    if (parsed.error || parsed.items.length === 0) {
      setError('json')
      return
    }
    if (parsed.isBatch) {
      if (account) {
        setError('json')
        return
      }
      setPreviewItems(parsed.items)
      setIsBatchMode(true)
      const selected = parsed.items.filter(
        (item) => item.selected && !item.unsupportedReason,
      )
      if (selected.length === 0) {
        setError('selection')
        return
      }
      importedBatch.mutate({
        provider,
        proxy_id: proxyID || undefined,
        items: selected.map((item) => ({
          name: item.name || undefined,
          provider: item.provider,
          auth_json: item.raw,
        })),
      })
      return
    }
    const only = parsed.items[0]
    const resolvedName = (name.trim() || only.name).trim()
    const length = Array.from(resolvedName).length
    if (length < 1 || length > 64) {
      setError('name')
      return
    }
    if (new TextEncoder().encode(authJSON).length > 65536) {
      setError('size')
      return
    }
    imported.mutate({
      provider: account
        ? account.provider
        : only.providerDetected
          ? only.provider
          : provider,
      name: resolvedName,
      auth_json: authJSON,
      replace_id: account?.id,
      proxy_id: proxyID || undefined,
    })
  }
  const readFiles = async (fileList: FileList | null) => {
    if (!fileList || fileList.length === 0) return
    setError(null)
    setBatchResult(null)
    const files = Array.from(fileList)
    if (account && files.length > 1) {
      setError('json')
      if (fileInput.current) fileInput.current.value = ''
      return
    }
    const totalSize = files.reduce((sum, file) => sum + file.size, 0)
    if (totalSize > MAX_IMPORT_BYTES) {
      setError('size')
      if (fileInput.current) fileInput.current.value = ''
      return
    }
    try {
      const loaded = await Promise.all(
        files.map(async (file) => ({
          name: file.name,
          content: await file.text(),
        })),
      )
      if (loaded.length === 1) {
        const single = loaded[0]
        setAuthJSON(single.content)
        const stem = single.name.replace(/\.json$/i, '')
        const parsed = parseImportPayload(single.content, provider, stem)
        if (parsed.error === 'limit') {
          setError('limit')
          setPreviewItems([])
          setIsBatchMode(false)
        } else if (parsed.error) {
          setError('json')
          setPreviewItems([])
          setIsBatchMode(false)
        } else if (account && parsed.isBatch) {
          setError('json')
          setPreviewItems([])
          setIsBatchMode(false)
        } else {
          setPreviewItems(parsed.items)
          setIsBatchMode(parsed.isBatch)
          if (!parsed.isBatch && parsed.items.length === 1) {
            const only = parsed.items[0]
            if (!account && !name.trim() && only.name) {
              setName(only.name)
            }
            if (
              !account &&
              only.providerDetected &&
              only.provider !== provider
            ) {
              setProvider(only.provider)
            }
          }
        }
      } else {
        const merged = mergeImportFiles(loaded, provider)
        setAuthJSON('')
        if (merged.error === 'limit') {
          setError('limit')
          setPreviewItems([])
          setIsBatchMode(false)
        } else if (merged.error || merged.items.length === 0) {
          setError('json')
          setPreviewItems([])
          setIsBatchMode(false)
        } else {
          setPreviewItems(merged.items)
          setIsBatchMode(true)
        }
      }
    } catch {
      setError('file')
    }
    if (fileInput.current) fileInput.current.value = ''
  }
  const toggleItem = (key: string) => {
    setPreviewItems((items) =>
      items.map((item) =>
        item.key === key && !item.unsupportedReason
          ? { ...item, selected: !item.selected }
          : item,
      ),
    )
  }
  const copy = async () => {
    if (!begin.data) return
    try {
      await navigator.clipboard.writeText(begin.data.url)
      setCopied(true)
    } catch {
      setError('copy')
    }
  }
  const failure =
    finish.error ?? imported.error ?? importedBatch.error ?? begin.error
  const fieldErrors = {
    name: 'accountNameInvalid',
    json: 'accountJSONInvalid',
    file: 'fileReadFailed',
    size: 'fileTooLarge',
    copy: 'copyKeyFailed',
    limit: 'accountLimitReached',
    selection: 'accountImportNoneSelected',
  } as const
  const selectedCount = previewItems.filter(
    (item) => item.selected && !item.unsupportedReason,
  ).length
  const singlePreview =
    !isBatchMode && previewItems.length === 1 ? previewItems[0] : null
  const formatLabels = {
    codex: 'Codex',
    cpa: 'CPA',
    sub2: 'Sub2API',
  } as const
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) close()
      }}
    >
      <DialogContent
        showCloseButton={false}
        className="max-h-[calc(100dvh-2rem)] overflow-y-auto [@media(pointer:coarse)]:[&_button]:min-h-11 [@media(pointer:coarse)]:[&_a]:min-h-11"
        onInteractOutside={(event) => {
          if (busy) event.preventDefault()
        }}
        onEscapeKeyDown={(event) => {
          if (busy) event.preventDefault()
        }}
        onCloseAutoFocus={(event) => {
          event.preventDefault()
          restoreFocus()
        }}
      >
        <DialogHeader>
          <DialogTitle>
            {t(account ? 'reauthorizeAccount' : 'connectAccountTitle')}
          </DialogTitle>
          <DialogDescription>
            {t(
              method === 'oauth'
                ? provider === 'xai' || provider === 'copilot'
                  ? 'deviceAuthorizationInstructions'
                  : 'authorizationInstructions'
                : provider === 'codex'
                  ? 'accountImportDescription'
                  : 'providerImportDescription',
              { provider: providerLabels[provider] },
            )}
          </DialogDescription>
        </DialogHeader>
        {batchResult ? (
          <div className="space-y-4">
            <p role="status" className="text-sm font-medium">
              {t('accountBatchImportSummary', {
                imported: batchResult.imported,
                skipped: batchResult.skipped,
                failed: batchResult.failed,
              })}
            </p>
            <ul className="max-h-64 divide-y divide-border overflow-y-auto rounded-lg border border-border">
              {batchResult.results.map((item) => (
                <li
                  key={item.index}
                  className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs"
                >
                  <div className="min-w-0">
                    <p className="truncate font-medium">
                      {item.name || `#${item.index + 1}`}
                    </p>
                    {item.error && (
                      <p className="text-muted-foreground">
                        {t(accountErrorCodeKey(item.error))}
                      </p>
                    )}
                  </div>
                  <div className="flex items-center gap-1.5">
                    {item.refreshed && (
                      <Status kind="info">{t('accountImportRefreshed')}</Status>
                    )}
                    <Status
                      kind={
                        item.status === 'imported'
                          ? 'success'
                          : item.status === 'skipped'
                            ? 'neutral'
                            : 'error'
                      }
                    >
                      {t(
                        item.status === 'imported'
                          ? 'accountImportStatusImported'
                          : item.status === 'skipped'
                            ? 'accountImportStatusSkipped'
                            : 'accountImportStatusFailed',
                      )}
                    </Status>
                  </div>
                </li>
              ))}
            </ul>
            <DialogFooter>
              <Button type="button" onClick={close}>
                {t('done')}
              </Button>
            </DialogFooter>
          </div>
        ) : (
          <form onSubmit={submit} noValidate className="space-y-5">
            <div className="space-y-2">
              <p id="provider-label" className="text-sm font-medium">
                {t('serviceProvider')}
              </p>
              <div
                role="group"
                aria-labelledby="provider-label"
                className="grid grid-cols-2 gap-2 sm:grid-cols-3"
              >
                {choices.map((id) => (
                  <Button
                    key={id}
                    type="button"
                    variant="ghost"
                    aria-label={providerLabels[id]}
                    aria-pressed={provider === id}
                    disabled={busy || Boolean(account) || Boolean(begin.data)}
                    className="relative h-auto min-w-0 flex-col gap-2 rounded-lg border border-border bg-card px-2 py-3 shadow-none hover:bg-muted aria-pressed:border-foreground aria-pressed:bg-muted dark:hover:bg-muted"
                    onClick={() => {
                      if (provider === id) return
                      setProvider(id)
                      if (id === 'copilot' || id === 'google-ultra') {
                        setMethod('oauth')
                        setIsBatchMode(false)
                        setPreviewItems([])
                      }
                      if (!isBatchMode) {
                        setAuthJSON('')
                        setPreviewItems([])
                      }
                      setCallback('')
                      setError(null)
                      begin.reset()
                      imported.reset()
                      importedBatch.reset()
                    }}
                  >
                    <ProviderLogo provider={id} />
                    <span className="whitespace-normal text-xs leading-5">
                      {id === 'antigravity'
                        ? 'Antigravity'
                        : providerLabels[id]}
                    </span>
                    {provider === id && (
                      <Check
                        className="absolute top-1.5 right-1.5 size-3"
                        aria-hidden="true"
                      />
                    )}
                  </Button>
                ))}
              </div>
            </div>
            {!(method === 'import' && isBatchMode) && (
              <div className="space-y-2">
                <label htmlFor="account-name" className="text-sm font-medium">
                  {t('accountName')}
                </label>
                <Input
                  id="account-name"
                  value={name}
                  onChange={(event) => setName(event.target.value)}
                  readOnly={Boolean(account) || Boolean(begin.data)}
                  maxLength={128}
                  disabled={busy}
                  aria-invalid={error === 'name'}
                />
              </div>
            )}
            {!account && (
              <div className="space-y-2">
                {proxies.isPending ? (
                  <p role="status" className="text-sm text-muted-foreground">
                    {t('loadingProxies')}
                  </p>
                ) : proxies.isError ? (
                  <p role="alert" className="text-sm text-error">
                    {t('proxiesLoadFailed')}
                  </p>
                ) : (
                  <ProxyPicker
                    value={proxyID}
                    onChange={setProxyID}
                    proxies={proxies.data.proxies}
                    disabled={busy || Boolean(begin.data)}
                  />
                )}
                <p className="text-xs leading-5 text-muted-foreground">
                  {t('accountProxyHint')}
                </p>
              </div>
            )}
            {!begin.data && canImport && (
              <div
                role="group"
                aria-label={t('connectionMethod')}
                className="flex flex-wrap gap-2"
              >
                <Button
                  type="button"
                  size="sm"
                  variant={method === 'oauth' ? 'secondary' : 'ghost'}
                  aria-pressed={method === 'oauth'}
                  onClick={() => {
                    setMethod('oauth')
                    setError(null)
                    imported.reset()
                    importedBatch.reset()
                  }}
                  disabled={busy}
                >
                  {t('accountOAuth')}
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant={method === 'import' ? 'secondary' : 'ghost'}
                  aria-pressed={method === 'import'}
                  onClick={() => {
                    setMethod('import')
                    setError(null)
                    begin.reset()
                  }}
                  disabled={busy}
                >
                  {t('accountImport')}
                </Button>
              </div>
            )}
            {method === 'import' ? (
              <div className="space-y-3">
                <input
                  ref={fileInput}
                  type="file"
                  multiple={!account}
                  accept=".json,application/json"
                  aria-label={t('authJSONFile')}
                  className="hidden"
                  onChange={(event) => {
                    readFiles(event.target.files).catch(() => setError('file'))
                  }}
                  disabled={busy}
                />
                <div className="flex flex-wrap items-center gap-2">
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => fileInput.current?.click()}
                    disabled={busy}
                  >
                    <Upload aria-hidden="true" />
                    {t('chooseAuthFile')}
                  </Button>
                  {isBatchMode && previewItems.length > 0 && (
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      disabled={busy}
                      onClick={() => {
                        setPreviewItems([])
                        setIsBatchMode(false)
                        setAuthJSON('')
                        setError(null)
                      }}
                    >
                      {t('accountImportClear')}
                    </Button>
                  )}
                </div>
                <p className="text-xs leading-5 text-muted-foreground">
                  {t('accountImportFormatsHint')}
                </p>
                {isBatchMode && previewItems.length > 0 ? (
                  <div className="space-y-2">
                    <p className="text-xs font-medium text-muted-foreground">
                      {t('accountImportPreviewCount', {
                        selected: selectedCount,
                        total: previewItems.length,
                      })}
                    </p>
                    <ul
                      className="max-h-56 divide-y divide-border overflow-y-auto rounded-lg border border-border"
                      aria-label={t('accountImportPreviewLabel')}
                    >
                      {previewItems.map((item) => (
                        <li
                          key={item.key}
                          className="flex items-start gap-3 px-3 py-2 text-xs"
                        >
                          <input
                            type="checkbox"
                            className="mt-0.5 size-4 accent-primary"
                            checked={item.selected && !item.unsupportedReason}
                            disabled={busy || Boolean(item.unsupportedReason)}
                            onChange={() => toggleItem(item.key)}
                            aria-label={item.name || item.provider}
                          />
                          <div className="min-w-0 flex-1 space-y-0.5">
                            <div className="flex flex-wrap items-center gap-1.5">
                              <span className="truncate font-medium">
                                {item.name || item.provider}
                              </span>
                              <span className="rounded border border-border px-1 py-0.5 text-[10px] text-muted-foreground">
                                {formatLabels[item.format]}
                              </span>
                              <span className="rounded border border-border px-1 py-0.5 text-[10px] text-muted-foreground">
                                {providerLabels[item.provider]}
                              </span>
                              {item.needsRefresh && (
                                <Status kind="info">
                                  {t('accountImportNeedsRefresh')}
                                </Status>
                              )}
                              {item.unsupportedReason && (
                                <Status kind="neutral">
                                  {t(
                                    item.unsupportedReason === 'api_key'
                                      ? 'accountImportSkippedAPIKey'
                                      : 'accountImportSkippedInvalid',
                                  )}
                                </Status>
                              )}
                            </div>
                            {(item.email || item.plan) && (
                              <p className="truncate text-muted-foreground">
                                {[item.email, item.plan]
                                  .filter(Boolean)
                                  .join(' · ')}
                              </p>
                            )}
                          </div>
                        </li>
                      ))}
                    </ul>
                  </div>
                ) : (
                  <div className="space-y-2">
                    <label htmlFor="auth-json" className="text-sm font-medium">
                      {t('authJSONContents')}
                    </label>
                    <Textarea
                      id="auth-json"
                      rows={6}
                      value={authJSON}
                      onChange={(event) => {
                        const value = event.target.value
                        setAuthJSON(value)
                        syncSingleTextPreview(value, provider)
                      }}
                      autoComplete="off"
                      spellCheck={false}
                      disabled={busy}
                      aria-invalid={error === 'json'}
                      className="resize-y font-mono"
                    />
                    {singlePreview && !singlePreview.unsupportedReason && (
                      <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                        <span>
                          {t('accountImportDetected', {
                            format: formatLabels[singlePreview.format],
                            provider: providerLabels[singlePreview.provider],
                          })}
                        </span>
                        {singlePreview.needsRefresh && (
                          <Status kind="info">
                            {t('accountImportNeedsRefreshHint')}
                          </Status>
                        )}
                      </div>
                    )}
                  </div>
                )}
              </div>
            ) : begin.data ? (
              <div className="space-y-5">
                <div className="flex flex-wrap gap-2">
                  <Button asChild>
                    <a
                      ref={authorizationLink}
                      href={begin.data.url}
                      target="_blank"
                      rel="noopener noreferrer"
                    >
                      {t('openAuthorization')}
                      <ArrowUpRight aria-hidden="true" />
                    </a>
                  </Button>
                  <Button
                    type="button"
                    variant="outline"
                    size="icon"
                    aria-label={t(copied ? 'copied' : 'copyAuthorization')}
                    title={t(copied ? 'copied' : 'copyAuthorization')}
                    onClick={copy}
                  >
                    <Copy aria-hidden="true" />
                  </Button>
                </div>
                {begin.data.user_code ? (
                  <DeviceAuthorization
                    key={begin.data.state}
                    authorization={begin.data}
                    onRestart={start}
                    onConnected={async () => {
                      pendingState.current = undefined
                      await onCreated()
                      onClose()
                    }}
                  />
                ) : (
                  <div className="space-y-2">
                    <label
                      htmlFor="oauth-callback"
                      className="text-sm font-medium"
                    >
                      {t('callbackURL')}
                    </label>
                    <Textarea
                      id="oauth-callback"
                      placeholder={`${begin.data.callback_url ?? callbackURLs[provider]}?...`}
                      rows={3}
                      value={callback}
                      onChange={(event) => setCallback(event.target.value)}
                      maxLength={8192}
                      autoComplete="off"
                      spellCheck={false}
                      disabled={busy}
                      aria-describedby="callback-hint"
                    />
                    <p
                      id="callback-hint"
                      className="text-sm leading-6 text-muted-foreground"
                    >
                      {t(
                        provider === 'claude'
                          ? 'callbackHintClaude'
                          : 'callbackHint',
                      )}
                    </p>
                  </div>
                )}
              </div>
            ) : null}
            {(error || failure) && (
              <p role="alert" className="text-sm leading-6 text-error">
                {t(error ? fieldErrors[error] : accountErrorKey(failure))}
              </p>
            )}
            <DialogFooter>
              <Button
                type="button"
                variant="outline"
                onClick={close}
                disabled={busy}
              >
                {t('cancel')}
              </Button>
              {finish.isError && (
                <Button
                  type="button"
                  variant="ghost"
                  onClick={start}
                  disabled={busy}
                >
                  {t('startAgain')}
                </Button>
              )}
              {!begin.data?.user_code && (
                <Button
                  type="submit"
                  disabled={
                    busy ||
                    (method === 'oauth' &&
                      Boolean(begin.data) &&
                      !callback.trim()) ||
                    (method === 'import' && isBatchMode && selectedCount === 0)
                  }
                >
                  {busy && (
                    <LoaderCircle
                      className="motion-safe:animate-spin"
                      aria-hidden="true"
                    />
                  )}
                  {t(
                    method === 'import'
                      ? isBatchMode
                        ? 'importAccountsBatch'
                        : 'importAccount'
                      : begin.data
                        ? 'completeAuthorization'
                        : 'startAuthorization',
                    isBatchMode ? { total: selectedCount } : undefined,
                  )}
                </Button>
              )}
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}
