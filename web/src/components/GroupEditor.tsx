import { useMemo, useRef, useState, type FormEvent } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ChevronDown, LoaderCircle, Search } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { accountOptions, providerLabels, type Provider } from '@/lib/accounts'
import { channelOptions } from '@/lib/channels'
import { Link } from '@tanstack/react-router'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuTrigger,
} from './ui/DropdownMenu'
import { authKey, type AuthState } from '@/lib/auth'
import {
  groupDetails,
  groupErrorKey,
  groupModelOptions,
  saveGroup,
  type GroupDetail,
} from '@/lib/groups'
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

type Props = { id?: number; onClose: () => void; onSaved: () => Promise<void> }
export function GroupEditor({ id, onClose, onSaved }: Props) {
  const { t } = useTranslation()
  const client = useQueryClient()
  const previousFocus = useRef(document.activeElement as HTMLElement | null)
  const restoreFocus = () => previousFocus.current?.focus()
  const query = useQuery({
    queryKey: ['group', id],
    queryFn: ({ signal }) => groupDetails(id!, signal),
    enabled: () =>
      Boolean(id) &&
      client.getQueryData<AuthState>(authKey)?.user?.role === 'admin',
    staleTime: 0,
  })
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onClose()
      }}
    >
      {!id || (query.data && !query.isFetching && !query.isError) ? (
        <GroupForm
          value={query.data}
          onClose={onClose}
          onSaved={onSaved}
          restoreFocus={restoreFocus}
        />
      ) : (
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t('editGroup')}</DialogTitle>
            <DialogDescription>{t('groupEditorDescription')}</DialogDescription>
          </DialogHeader>
          {query.isError ? (
            <div role="alert" className="space-y-3">
              <p className="text-sm text-error">{t('groupsLoadFailed')}</p>
              <Button variant="outline" onClick={() => query.refetch()}>
                {t('reconnect')}
              </Button>
            </div>
          ) : (
            <p role="status" className="text-sm text-muted-foreground">
              {t('loadingGroups')}
            </p>
          )}
        </DialogContent>
      )}
    </Dialog>
  )
}
function GroupForm({
  value,
  onClose,
  onSaved,
  restoreFocus,
}: {
  value?: GroupDetail
  onClose: () => void
  onSaved: () => Promise<void>
  restoreFocus: () => void
}) {
  const { t } = useTranslation()
  const [name, setName] = useState(value?.name ?? '')
  const [enabled, setEnabled] = useState(value?.enabled ?? true)
  const [selected, setSelected] = useState<string[]>(
    value?.resources
      ?.filter((resource) => resource.kind === 'subscription')
      .map((resource) => resource.id) ??
      value?.account_ids ??
      [],
  )
  const [selectedChannels, setSelectedChannels] = useState<string[]>(
    value?.resources
      ?.filter((resource) => resource.kind === 'channel')
      .map((resource) => resource.id) ?? [],
  )
  const [preference, setPreference] = useState<
    'protocol' | 'subscription_first' | 'api_first'
  >(value?.routing.preference ?? 'subscription_first')
  const [fallback, setFallback] = useState(
    value?.routing.allow_api_fallback ?? false,
  )
  const [sticky, setSticky] = useState(value?.routing.session_sticky ?? false)
  const [failover, setFailover] = useState(
    value?.routing.quota_failover ?? true,
  )
  const [restricted, setRestricted] = useState(
    value?.restricted_models ?? false,
  )
  const [models, setModels] = useState(value?.allowed_models.join('\n') ?? '')
  const [accountCategoryFilter, setAccountCategoryFilter] = useState('__all__')
  const [modelSearch, setModelSearch] = useState('')
  const [modelProviderFilter, setModelProviderFilter] = useState('all')
  const [invalid, setInvalid] = useState(false)
  const accounts = useQuery(accountOptions)
  const channels = useQuery(channelOptions)
  const selectedResourceIDs = useMemo(
    () => [...selected, ...selectedChannels],
    [selected, selectedChannels],
  )
  const modelCatalogs = useQuery({
    ...groupModelOptions,
    enabled: restricted && selectedResourceIDs.length > 0,
  })
  const accountCategories = useMemo(() => {
    const set = new Set<string>()
    for (const account of accounts.data?.accounts ?? []) {
      if (account.category) set.add(account.category)
    }
    return Array.from(set).sort((a, b) => a.localeCompare(b))
  }, [accounts.data?.accounts])
  const filteredAccounts = useMemo(() => {
    const list = accounts.data?.accounts ?? []
    if (accountCategoryFilter === '__all__') return list
    if (accountCategoryFilter === '__uncategorized__') {
      return list.filter((account) => !account.category)
    }
    return list.filter((account) => account.category === accountCategoryFilter)
  }, [accounts.data?.accounts, accountCategoryFilter])
  const parsedModels = useMemo(() => {
    const seen = new Set<string>()
    const list: string[] = []
    for (const line of models.split(/\r?\n/)) {
      const trimmed = line.trim()
      if (trimmed && !seen.has(trimmed)) {
        seen.add(trimmed)
        list.push(trimmed)
      }
    }
    return list
  }, [models])
  const selectedModelSet = useMemo(() => new Set(parsedModels), [parsedModels])
  const discoveredModels = useMemo(() => {
    const selectedSet = new Set(selectedResourceIDs)
    const map = new Map<
      string,
      { id: string; providers: Set<string>; hidden: boolean }
    >()
    let unknownCount = 0
    for (const resource of modelCatalogs.data?.resources ?? []) {
      if (!selectedSet.has(resource.id)) continue
      if (!resource.known) {
        unknownCount++
        continue
      }
      for (const id of resource.models) {
        const existing = map.get(id)
        if (existing) {
          existing.providers.add(resource.provider)
          existing.hidden = false
        } else {
          map.set(id, {
            id,
            providers: new Set([resource.provider]),
            hidden: false,
          })
        }
      }
      for (const id of resource.hidden_models) {
        const existing = map.get(id)
        if (existing) {
          existing.providers.add(resource.provider)
        } else {
          map.set(id, {
            id,
            providers: new Set([resource.provider]),
            hidden: true,
          })
        }
      }
    }
    const items = Array.from(map.values())
      .map((entry) => ({
        id: entry.id,
        providers: Array.from(entry.providers).sort(),
        hidden: entry.hidden,
      }))
      .sort((a, b) => {
        if (a.hidden !== b.hidden) return a.hidden ? 1 : -1
        return a.id.localeCompare(b.id)
      })
    const providers = Array.from(
      new Set(items.flatMap((item) => item.providers)),
    ).sort()
    return { items, providers, unknownCount }
  }, [modelCatalogs.data?.resources, selectedResourceIDs])
  const activeModelProvider =
    modelProviderFilter !== 'all' &&
    discoveredModels.providers.includes(modelProviderFilter)
      ? modelProviderFilter
      : 'all'
  const filteredDiscoveredModels = useMemo(() => {
    const needle = modelSearch.trim().toLowerCase()
    return discoveredModels.items.filter((item) => {
      if (
        activeModelProvider !== 'all' &&
        !item.providers.includes(activeModelProvider)
      ) {
        return false
      }
      if (!needle) return true
      if (item.id.toLowerCase().includes(needle)) return true
      return item.providers.some((provider) =>
        (providerLabels[provider as Provider] ?? provider)
          .toLowerCase()
          .includes(needle),
      )
    })
  }, [discoveredModels.items, activeModelProvider, modelSearch])
  const customModels = useMemo(() => {
    const discoveredSet = new Set(discoveredModels.items.map((item) => item.id))
    return parsedModels.filter((id) => !discoveredSet.has(id))
  }, [discoveredModels.items, parsedModels])
  const updateModelList = (next: string[]) => {
    setModels(next.join('\n'))
  }
  const toggleModel = (modelID: string, checked: boolean) => {
    if (checked) {
      if (selectedModelSet.has(modelID) || parsedModels.length >= 100) return
      updateModelList([...parsedModels, modelID])
    } else {
      updateModelList(parsedModels.filter((id) => id !== modelID))
    }
  }
  const selectVisibleModels = () => {
    const next = [...parsedModels]
    const seen = new Set(next)
    for (const item of filteredDiscoveredModels) {
      if (next.length >= 100) break
      if (!seen.has(item.id)) {
        seen.add(item.id)
        next.push(item.id)
      }
    }
    updateModelList(next)
  }
  const clearVisibleModels = () => {
    if (modelSearch.trim() || activeModelProvider !== 'all') {
      const toRemove = new Set(filteredDiscoveredModels.map((item) => item.id))
      updateModelList(parsedModels.filter((id) => !toRemove.has(id)))
    } else {
      updateModelList([])
    }
  }
  const mutation = useMutation({ mutationFn: saveGroup, onSuccess: onSaved })
  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (mutation.isPending || !accounts.data || !channels.data) return
    const valid = name.trim().length > 0 && Array.from(name.trim()).length <= 64
    setInvalid(!valid)
    if (valid)
      mutation.mutate({
        id: value?.id,
        name: name.trim(),
        enabled,
        resources: [
          ...selected.map((id) => ({ kind: 'subscription' as const, id })),
          ...selectedChannels.map((id) => ({ kind: 'channel' as const, id })),
        ],
        routing: {
          preference,
          allow_api_fallback: fallback,
          session_sticky: sticky,
          quota_failover: failover,
        },
        model_policy: {
          restricted,
          models: models
            .split(/\r?\n/)
            .map((value) => value.trim())
            .filter(Boolean),
        },
      })
  }
  return (
    <DialogContent
      onCloseAutoFocus={(event) => {
        event.preventDefault()
        restoreFocus()
      }}
      showCloseButton={false}
      className="max-h-[calc(100dvh-2rem)] overflow-y-auto"
      onInteractOutside={(event) => {
        if (mutation.isPending) event.preventDefault()
      }}
      onEscapeKeyDown={(event) => {
        if (mutation.isPending) event.preventDefault()
      }}
    >
      <DialogHeader>
        <DialogTitle>{t(value ? 'editGroup' : 'createGroup')}</DialogTitle>
        <DialogDescription>{t('groupEditorDescription')}</DialogDescription>
      </DialogHeader>
      <form className="space-y-5" onSubmit={submit} noValidate>
        <div className="space-y-2">
          <label htmlFor="group-name" className="text-sm font-medium">
            {t('groupName')}
          </label>
          <Input
            id="group-name"
            value={name}
            maxLength={128}
            onChange={(event) => setName(event.target.value)}
            disabled={mutation.isPending}
            aria-invalid={invalid}
          />
          {invalid && (
            <p role="alert" className="text-sm text-error">
              {t('groupInputInvalid')}
            </p>
          )}
        </div>
        <label className="flex items-center gap-3 text-sm">
          <input
            type="checkbox"
            checked={enabled}
            onChange={(event) => setEnabled(event.target.checked)}
            disabled={mutation.isPending}
            className="size-4 accent-primary focus-visible:ring-2 focus-visible:ring-ring"
          />
          {t('groupEnabled')}
        </label>
        <fieldset className="space-y-2" disabled={mutation.isPending}>
          <legend className="text-sm font-medium">{t('groupAccounts')}</legend>
          <p className="text-xs leading-5 text-muted-foreground">
            {t('groupAccountsHint')}
          </p>
          {accounts.isPending ? (
            <p role="status" className="py-3 text-sm text-muted-foreground">
              {t('loadingAccounts')}
            </p>
          ) : accounts.isError ? (
            <div role="alert" className="space-y-2">
              <p className="text-sm text-error">{t('accountsLoadFailed')}</p>
              <Button
                type="button"
                variant="outline"
                onClick={() => accounts.refetch()}
              >
                {t('reconnect')}
              </Button>
            </div>
          ) : accounts.data.accounts.length === 0 ? (
            <p className="py-3 text-sm text-muted-foreground">
              {t('groupNoAccounts')}
            </p>
          ) : (
            <div className="space-y-2">
              {accountCategories.length > 0 && (
                <div className="flex flex-wrap gap-1.5">
                  <button
                    type="button"
                    aria-pressed={accountCategoryFilter === '__all__'}
                    onClick={() => setAccountCategoryFilter('__all__')}
                    className={`rounded-md border px-2 py-0.5 text-xs transition-colors ${
                      accountCategoryFilter === '__all__'
                        ? 'border-primary bg-primary text-primary-foreground'
                        : 'border-border bg-background text-muted-foreground hover:bg-muted hover:text-foreground'
                    }`}
                  >
                    {t('groupAccountsAllCategories')}
                  </button>
                  {accountCategories.map((category) => (
                    <button
                      key={category}
                      type="button"
                      aria-pressed={accountCategoryFilter === category}
                      onClick={() => setAccountCategoryFilter(category)}
                      className={`rounded-md border px-2 py-0.5 text-xs transition-colors ${
                        accountCategoryFilter === category
                          ? 'border-primary bg-primary text-primary-foreground'
                          : 'border-border bg-background text-muted-foreground hover:bg-muted hover:text-foreground'
                      }`}
                    >
                      {category}
                    </button>
                  ))}
                  {accounts.data.accounts.some((a) => !a.category) && (
                    <button
                      type="button"
                      aria-pressed={
                        accountCategoryFilter === '__uncategorized__'
                      }
                      onClick={() =>
                        setAccountCategoryFilter('__uncategorized__')
                      }
                      className={`rounded-md border px-2 py-0.5 text-xs transition-colors ${
                        accountCategoryFilter === '__uncategorized__'
                          ? 'border-primary bg-primary text-primary-foreground'
                          : 'border-border bg-background text-muted-foreground hover:bg-muted hover:text-foreground'
                      }`}
                    >
                      {t('groupAccountsUncategorized')}
                    </button>
                  )}
                </div>
              )}
              <div className="max-h-60 divide-y divide-border overflow-y-auto rounded-lg border border-border">
                {filteredAccounts.map((account) => (
                  <label
                    key={account.id}
                    className="flex cursor-pointer items-start gap-3 px-3 py-3 hover:bg-muted"
                  >
                    <input
                      type="checkbox"
                      checked={selected.includes(account.id)}
                      onChange={(event) =>
                        setSelected((ids) =>
                          event.target.checked
                            ? [...ids, account.id]
                            : ids.filter((id) => id !== account.id),
                        )
                      }
                      className="mt-0.5 size-4 shrink-0 accent-primary focus-visible:ring-2 focus-visible:ring-ring"
                    />
                    <span className="min-w-0 text-sm">
                      <span className="flex flex-wrap items-center gap-1.5 font-medium">
                        <span className="break-words">{account.name}</span>
                        {account.category && (
                          <span className="rounded border border-border bg-muted px-1.5 py-0.5 text-[11px] font-normal text-muted-foreground">
                            {account.category}
                          </span>
                        )}
                      </span>
                      <span className="mt-0.5 block break-words text-xs text-muted-foreground">
                        {providerLabels[account.provider]} · {account.email}
                        {!account.enabled && ` · ${t('disabled')}`}
                      </span>
                    </span>
                  </label>
                ))}
              </div>
            </div>
          )}
        </fieldset>
        <fieldset className="space-y-2" disabled={mutation.isPending}>
          <legend className="text-sm font-medium">{t('channelsTitle')}</legend>
          <p className="text-xs leading-5 text-muted-foreground">
            {t('groupChannelsHint')}
          </p>
          {channels.isPending ? (
            <p role="status" className="py-3 text-sm text-muted-foreground">
              {t('loadingChannels')}
            </p>
          ) : channels.isError ? (
            <div role="alert" className="space-y-2">
              <p className="text-sm text-error">{t('channelsLoadFailed')}</p>
              <Button
                type="button"
                variant="outline"
                onClick={() => channels.refetch()}
              >
                {t('reconnect')}
              </Button>
            </div>
          ) : channels.data.channels.length === 0 ? (
            <div className="space-y-1 py-2">
              <p className="text-sm text-muted-foreground">
                {t('channelsEmpty')}
              </p>
              <Link
                to="/channels"
                onClick={onClose}
                className="text-sm underline underline-offset-4"
              >
                {t('addChannel')}
              </Link>
            </div>
          ) : (
            <div className="max-h-60 divide-y divide-border overflow-y-auto rounded-lg border border-border">
              {channels.data.channels.map((channel) => (
                <label
                  key={channel.id}
                  className="flex cursor-pointer items-start gap-3 px-3 py-3 hover:bg-muted"
                >
                  <input
                    type="checkbox"
                    checked={selectedChannels.includes(channel.id)}
                    onChange={(event) =>
                      setSelectedChannels((ids) =>
                        event.target.checked
                          ? [...ids, channel.id]
                          : ids.filter((id) => id !== channel.id),
                      )
                    }
                    className="mt-0.5 size-4 shrink-0 accent-primary focus-visible:ring-2 focus-visible:ring-ring"
                  />
                  <span className="min-w-0 text-sm">
                    <span className="block break-words font-medium">
                      {channel.name}
                    </span>
                    <span className="mt-0.5 block break-all text-xs text-muted-foreground">
                      {channel.base_url}
                      {!channel.enabled && ` · ${t('disabled')}`}
                    </span>
                  </span>
                </label>
              ))}
            </div>
          )}
        </fieldset>
        <fieldset className="space-y-3" disabled={mutation.isPending}>
          <legend className="text-sm font-medium">{t('groupRouting')}</legend>
          <DropdownMenu modal={false}>
            <DropdownMenuTrigger asChild>
              <Button
                type="button"
                variant="outline"
                className="w-full justify-between"
                aria-label={t('groupRouting')}
              >
                <span>
                  {t(
                    preference === 'subscription_first'
                      ? 'routingSubscriptionFirst'
                      : preference === 'api_first'
                        ? 'routingAPIFirst'
                        : 'routingProtocol',
                  )}
                </span>
                <ChevronDown aria-hidden="true" className="size-4" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent className="w-(--radix-dropdown-menu-trigger-width)">
              <DropdownMenuRadioGroup
                value={preference}
                onValueChange={(value) =>
                  setPreference(value as typeof preference)
                }
              >
                {(['subscription_first', 'api_first', 'protocol'] as const).map(
                  (mode) => (
                    <DropdownMenuRadioItem key={mode} value={mode}>
                      {t(
                        mode === 'subscription_first'
                          ? 'routingSubscriptionFirst'
                          : mode === 'api_first'
                            ? 'routingAPIFirst'
                            : 'routingProtocol',
                      )}
                    </DropdownMenuRadioItem>
                  ),
                )}
              </DropdownMenuRadioGroup>
            </DropdownMenuContent>
          </DropdownMenu>
          {preference === 'subscription_first' && (
            <label className="flex items-start gap-3 text-sm">
              <input
                type="checkbox"
                checked={fallback}
                onChange={(event) => setFallback(event.target.checked)}
                className="mt-0.5 size-4 shrink-0 accent-primary focus-visible:ring-2 focus-visible:ring-ring"
              />
              <span>{t('allowAPIFallback')}</span>
            </label>
          )}
          <p className="text-xs leading-5 text-muted-foreground">
            {t(
              preference === 'subscription_first'
                ? 'apiFallbackHint'
                : preference === 'api_first'
                  ? 'apiPriorityHint'
                  : 'protocolRoutingHint',
            )}
          </p>
          <label className="flex items-start gap-3 text-sm">
            <input
              type="checkbox"
              checked={sticky}
              onChange={(event) => setSticky(event.target.checked)}
              aria-describedby="group-session-sticky-hint"
              className="mt-0.5 size-4 shrink-0 accent-primary focus-visible:ring-2 focus-visible:ring-ring"
            />
            <span>{t('sessionSticky')}</span>
          </label>
          <p
            id="group-session-sticky-hint"
            className="text-xs leading-5 text-muted-foreground"
          >
            {t('sessionStickyHint')}
          </p>
          <label className="flex items-start gap-3 text-sm">
            <input
              type="checkbox"
              checked={failover}
              onChange={(event) => setFailover(event.target.checked)}
              aria-describedby="group-quota-failover-hint"
              className="mt-0.5 size-4 shrink-0 accent-primary focus-visible:ring-2 focus-visible:ring-ring"
            />
            <span>{t('quotaFailover')}</span>
          </label>
          <p
            id="group-quota-failover-hint"
            className="text-xs leading-5 text-muted-foreground"
          >
            {t('quotaFailoverHint')}
          </p>
        </fieldset>
        <fieldset className="space-y-3" disabled={mutation.isPending}>
          <legend className="text-sm font-medium">
            {t('groupModelPolicy')}
          </legend>
          <label className="flex items-center gap-3 text-sm">
            <input
              type="checkbox"
              className="size-4 accent-primary focus-visible:ring-2 focus-visible:ring-ring"
              checked={restricted}
              onChange={(event) => setRestricted(event.target.checked)}
            />
            {t('groupRestrictModels')}
          </label>
          {restricted ? (
            <div className="space-y-3">
              <div className="space-y-2 rounded-lg border border-border p-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <span className="text-xs font-medium text-muted-foreground">
                    {t('groupModelPickerLabel')}
                  </span>
                  <span className="text-xs tabular-nums text-muted-foreground">
                    {t('groupModelPickerSelectedCount', {
                      count: parsedModels.length,
                      max: 100,
                    })}
                  </span>
                </div>
                {selectedResourceIDs.length === 0 ? (
                  <p className="text-xs leading-5 text-muted-foreground">
                    {t('groupModelPickerNoResources')}
                  </p>
                ) : modelCatalogs.isPending ? (
                  <p
                    role="status"
                    className="flex items-center gap-2 py-2 text-xs text-muted-foreground"
                  >
                    <LoaderCircle
                      className="size-3.5 motion-safe:animate-spin"
                      aria-hidden="true"
                    />
                    {t('groupModelPickerLoading')}
                  </p>
                ) : modelCatalogs.isError ? (
                  <p className="text-xs leading-5 text-muted-foreground">
                    {t('groupModelPickerLoadFailed')}
                  </p>
                ) : discoveredModels.items.length === 0 ? (
                  <p className="text-xs leading-5 text-muted-foreground">
                    {t('groupModelPickerEmpty')}
                  </p>
                ) : (
                  <div className="space-y-2.5">
                    <div className="flex flex-wrap items-center gap-2">
                      <div className="relative min-w-0 flex-1">
                        <Search
                          className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground"
                          aria-hidden="true"
                        />
                        <Input
                          value={modelSearch}
                          onChange={(event) =>
                            setModelSearch(event.target.value)
                          }
                          placeholder={t('groupModelPickerSearch')}
                          aria-label={t('groupModelPickerSearch')}
                          className="h-8 pl-8 text-xs"
                        />
                      </div>
                      <div className="flex items-center gap-1.5">
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          className="h-8 px-2.5 text-xs"
                          disabled={
                            filteredDiscoveredModels.length === 0 ||
                            parsedModels.length >= 100
                          }
                          onClick={selectVisibleModels}
                        >
                          {t('groupModelPickerSelectAll')}
                        </Button>
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          className="h-8 px-2.5 text-xs"
                          disabled={parsedModels.length === 0}
                          onClick={clearVisibleModels}
                        >
                          {t('groupModelPickerClearAll')}
                        </Button>
                      </div>
                    </div>
                    {discoveredModels.providers.length > 1 && (
                      <div className="flex flex-wrap gap-1.5">
                        <button
                          type="button"
                          aria-pressed={activeModelProvider === 'all'}
                          onClick={() => setModelProviderFilter('all')}
                          className={`rounded-md border px-2 py-0.5 text-xs transition-colors ${
                            activeModelProvider === 'all'
                              ? 'border-primary bg-primary text-primary-foreground'
                              : 'border-border bg-background text-muted-foreground hover:bg-muted hover:text-foreground'
                          }`}
                        >
                          {t('groupModelPickerAllProviders')}
                        </button>
                        {discoveredModels.providers.map((provider) => (
                          <button
                            key={provider}
                            type="button"
                            aria-pressed={activeModelProvider === provider}
                            onClick={() => setModelProviderFilter(provider)}
                            className={`rounded-md border px-2 py-0.5 text-xs transition-colors ${
                              activeModelProvider === provider
                                ? 'border-primary bg-primary text-primary-foreground'
                                : 'border-border bg-background text-muted-foreground hover:bg-muted hover:text-foreground'
                            }`}
                          >
                            {providerLabels[provider as Provider] ?? provider}
                          </button>
                        ))}
                      </div>
                    )}
                    {filteredDiscoveredModels.length === 0 ? (
                      <p className="py-2 text-xs text-muted-foreground">
                        {t('groupModelPickerNoMatch')}
                      </p>
                    ) : (
                      <div className="max-h-56 divide-y divide-border overflow-y-auto rounded-md border border-border">
                        {filteredDiscoveredModels.map((item) => {
                          const checked = selectedModelSet.has(item.id)
                          const atLimit = !checked && parsedModels.length >= 100
                          return (
                            <label
                              key={item.id}
                              className={`flex items-center justify-between gap-2 px-2.5 py-2 text-xs ${
                                atLimit
                                  ? 'cursor-not-allowed opacity-60'
                                  : 'cursor-pointer hover:bg-muted'
                              }`}
                            >
                              <span className="flex min-w-0 items-center gap-2.5">
                                <input
                                  type="checkbox"
                                  checked={checked}
                                  disabled={atLimit}
                                  onChange={(event) =>
                                    toggleModel(item.id, event.target.checked)
                                  }
                                  className="size-4 shrink-0 accent-primary focus-visible:ring-2 focus-visible:ring-ring"
                                />
                                <span className="truncate font-mono text-xs text-foreground">
                                  {item.id}
                                </span>
                                {item.hidden && (
                                  <span className="shrink-0 rounded border border-border px-1.5 py-0.5 text-[10px] text-muted-foreground">
                                    {t('catalogHiddenModel')}
                                  </span>
                                )}
                              </span>
                              <span className="flex shrink-0 flex-wrap justify-end gap-1">
                                {item.providers.map((provider) => (
                                  <span
                                    key={provider}
                                    className="rounded border border-border bg-muted px-1.5 py-0.5 text-[10px] text-muted-foreground"
                                  >
                                    {providerLabels[provider as Provider] ??
                                      provider}
                                  </span>
                                ))}
                              </span>
                            </label>
                          )
                        })}
                      </div>
                    )}
                    {discoveredModels.unknownCount > 0 && (
                      <p className="text-xs leading-5 text-muted-foreground">
                        {t('groupModelPickerUnknownResources')}
                      </p>
                    )}
                  </div>
                )}
                {customModels.length > 0 && (
                  <div className="space-y-1.5 border-t border-border pt-2">
                    <p className="text-xs font-medium text-muted-foreground">
                      {t('groupModelPickerCustom')}
                    </p>
                    <div className="flex flex-wrap gap-1.5">
                      {customModels.map((modelID) => (
                        <label
                          key={modelID}
                          className="flex cursor-pointer items-center gap-1.5 rounded-md border border-border bg-muted/50 px-2 py-1 font-mono text-xs"
                        >
                          <input
                            type="checkbox"
                            checked
                            onChange={(event) =>
                              toggleModel(modelID, event.target.checked)
                            }
                            className="size-3.5 accent-primary"
                          />
                          <span>{modelID}</span>
                        </label>
                      ))}
                    </div>
                  </div>
                )}
                {parsedModels.length >= 100 && (
                  <p role="status" className="text-xs text-warning">
                    {t('groupModelPickerLimitReached', { max: 100 })}
                  </p>
                )}
              </div>
              <div className="space-y-2">
                <label htmlFor="group-models" className="text-sm font-medium">
                  {t('groupAllowedModels')}
                </label>
                <Textarea
                  id="group-models"
                  rows={4}
                  maxLength={16100}
                  spellCheck={false}
                  value={models}
                  onChange={(event) => setModels(event.target.value)}
                  aria-describedby="group-models-hint"
                  className="font-mono text-sm"
                />
                <p
                  id="group-models-hint"
                  className="text-xs leading-5 text-muted-foreground"
                >
                  {t('groupModelsHint')}
                </p>
                {!models.trim() && (
                  <p role="status" className="text-sm text-warning">
                    {t('groupNoModels')}
                  </p>
                )}
              </div>
            </div>
          ) : (
            <p className="text-xs leading-5 text-muted-foreground">
              {t('groupAllModelsHint')}
            </p>
          )}
        </fieldset>
        {mutation.isError && (
          <p role="alert" className="text-sm text-error">
            {t(groupErrorKey(mutation.error))}
          </p>
        )}
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            onClick={onClose}
            disabled={mutation.isPending}
          >
            {t('cancel')}
          </Button>
          <Button
            type="submit"
            disabled={mutation.isPending || !accounts.data || !channels.data}
          >
            {mutation.isPending && (
              <LoaderCircle
                aria-hidden="true"
                className="motion-safe:animate-spin"
              />
            )}
            {t('saveGroup')}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  )
}
