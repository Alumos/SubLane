import { useState, type FormEvent } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Building2,
  Check,
  ChevronsUpDown,
  Pencil,
  Plus,
  RotateCw,
  Trash2,
} from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { deleteWorkspace, renameWorkspace, tenantsOptions } from '@/lib/tenants'
import { selectedWorkspace, selectWorkspace } from '@/lib/workspace'
import { WorkspaceCreate } from './WorkspaceCreate'
import { Button } from './ui/Button'
import { Input } from './ui/Input'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from './ui/Dialog'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from './ui/DropdownMenu'

export function WorkspaceSelect({
  onDeleted,
}: { onDeleted?: () => void } = {}) {
  const { t } = useTranslation()
  const client = useQueryClient()
  const query = useQuery(tenantsOptions)
  const [creating, setCreating] = useState(false)
  const [renaming, setRenaming] = useState(false)
  const [renameValue, setRenameValue] = useState('')
  const [renameInvalid, setRenameInvalid] = useState(false)
  const [deleting, setDeleting] = useState(false)
  const currentID = selectedWorkspace()
  const current = query.data?.tenants.find((tenant) => tenant.id === currentID)

  const renameMutation = useMutation({
    mutationFn: (name: string) => renameWorkspace(currentID, { name }),
    onSuccess: async () => {
      setRenaming(false)
      await client.invalidateQueries({ queryKey: ['tenants'] })
    },
  })

  const deleteMutation = useMutation({
    mutationFn: () => deleteWorkspace(currentID),
    onSuccess: async () => {
      setDeleting(false)
      const remaining = (query.data?.tenants ?? []).filter(
        (tenant) => tenant.id !== currentID && tenant.status === 'active',
      )
      const fallback =
        remaining.find((tenant) => tenant.id === 1) ?? remaining[0]
      selectWorkspace(fallback ? fallback.id : 1)
      await client.invalidateQueries({ queryKey: ['tenants'] })
      if (onDeleted) {
        onDeleted()
      } else {
        window.location.assign('/')
      }
    },
  })

  const openRename = () => {
    setRenameValue(current?.name ?? '')
    setRenameInvalid(false)
    renameMutation.reset()
    setRenaming(true)
  }

  const openDelete = () => {
    deleteMutation.reset()
    setDeleting(true)
  }

  const submitRename = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const trimmed = renameValue.trim()
    const bad = !trimmed || [...trimmed].length > 64
    setRenameInvalid(bad)
    if (bad || renameMutation.isPending) return
    renameMutation.mutate(trimmed)
  }

  return (
    <div className="min-w-0 flex-1">
      <DropdownMenu modal={false}>
        <DropdownMenuTrigger asChild>
          <button
            type="button"
            aria-label={
              current ? `${t('workspace')}: ${current.name}` : t('workspace')
            }
            className="flex h-10 w-full min-w-0 items-center gap-2 rounded-lg border border-border bg-background px-2.5 text-start text-sm font-medium outline-none transition-colors hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring [@media(pointer:coarse)]:min-h-11"
          >
            <Building2 aria-hidden="true" className="size-4 shrink-0" />
            <span className="min-w-0 flex-1 truncate" title={current?.name}>
              {current?.name ?? t('workspace')}
            </span>
            <ChevronsUpDown
              aria-hidden="true"
              className="size-4 shrink-0 text-muted-foreground"
            />
          </button>
        </DropdownMenuTrigger>
        <DropdownMenuContent
          align="start"
          sideOffset={8}
          className="w-64 max-w-[calc(100vw-2rem)] p-2"
        >
          <DropdownMenuLabel className="px-2 py-2 text-xs text-muted-foreground">
            {t('workspaces')}
          </DropdownMenuLabel>
          {query.isPending ? (
            <p
              role="status"
              className="px-2 py-3 text-sm text-muted-foreground"
            >
              {t('loading')}
            </p>
          ) : query.isError ? (
            <div className="space-y-1">
              <p role="alert" className="px-2 py-2 text-sm text-error">
                {t('workspaceListFailed')}
              </p>
              <DropdownMenuItem
                onSelect={() => {
                  query.refetch()
                }}
              >
                <RotateCw aria-hidden="true" />
                {t('reconnect')}
              </DropdownMenuItem>
            </div>
          ) : query.data.tenants.length === 0 ? (
            <p className="px-2 py-3 text-sm text-muted-foreground">
              {t('workspaceNoneActive')}
            </p>
          ) : (
            query.data.tenants.map((tenant) => (
              <DropdownMenuItem
                key={tenant.id}
                disabled={tenant.status !== 'active'}
                aria-current={tenant.id === currentID ? 'true' : undefined}
                onSelect={() => {
                  if (tenant.id === currentID) return
                  selectWorkspace(tenant.id)
                  window.location.assign('/')
                }}
              >
                <span className="min-w-0 flex-1 truncate" title={tenant.name}>
                  {tenant.name}
                </span>
                {tenant.id === currentID && (
                  <Check aria-hidden="true" className="size-4" />
                )}
              </DropdownMenuItem>
            ))
          )}
          <DropdownMenuSeparator />
          {current?.can_manage && (
            <DropdownMenuItem onSelect={openRename}>
              <span className="min-w-0 flex-1">{t('workspaceRename')}</span>
              <Pencil aria-hidden="true" className="size-4" />
            </DropdownMenuItem>
          )}
          {current?.can_delete && (
            <DropdownMenuItem
              className="text-error focus:text-error"
              onSelect={openDelete}
            >
              <span className="min-w-0 flex-1">{t('workspaceDelete')}</span>
              <Trash2 aria-hidden="true" className="size-4" />
            </DropdownMenuItem>
          )}
          <DropdownMenuItem onSelect={() => setCreating(true)}>
            <span className="min-w-0 flex-1">{t('workspaceCreate')}</span>
            <Plus aria-hidden="true" className="size-4" />
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
      <WorkspaceCreate open={creating} onOpenChange={setCreating} />
      <Dialog
        open={renaming}
        onOpenChange={(value) => {
          if (!renameMutation.isPending) setRenaming(value)
        }}
      >
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{t('workspaceRename')}</DialogTitle>
            <DialogDescription>
              {t('workspaceRenameDescription')}
            </DialogDescription>
          </DialogHeader>
          <form onSubmit={submitRename} className="space-y-4" noValidate>
            <div className="space-y-2">
              <label
                htmlFor="workspace-rename-input"
                className="text-sm font-medium"
              >
                {t('workspaceName')}
              </label>
              <Input
                id="workspace-rename-input"
                value={renameValue}
                onChange={(event) => setRenameValue(event.target.value)}
                required
                maxLength={64}
                autoFocus
                disabled={renameMutation.isPending}
                aria-invalid={renameInvalid}
              />
              {renameInvalid && (
                <p role="alert" className="text-sm text-error">
                  {t('workspaceNameInvalid')}
                </p>
              )}
            </div>
            {renameMutation.isError && (
              <p role="alert" className="text-sm text-error">
                {t('workspaceRenameFailed')}
              </p>
            )}
            <DialogFooter>
              <Button
                type="button"
                variant="outline"
                disabled={renameMutation.isPending}
                onClick={() => setRenaming(false)}
              >
                {t('cancel')}
              </Button>
              <Button type="submit" disabled={renameMutation.isPending}>
                {t('workspaceSave')}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
      <Dialog
        open={deleting}
        onOpenChange={(value) => {
          if (!deleteMutation.isPending) setDeleting(value)
        }}
      >
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{t('workspaceDeleteTitle')}</DialogTitle>
            <DialogDescription>
              {t('workspaceDeleteDescription', { name: current?.name ?? '' })}
            </DialogDescription>
          </DialogHeader>
          {deleteMutation.isError && (
            <p role="alert" className="text-sm text-error">
              {t('workspaceDeleteFailed')}
            </p>
          )}
          <DialogFooter>
            <Button
              type="button"
              variant="outline"
              disabled={deleteMutation.isPending}
              onClick={() => setDeleting(false)}
            >
              {t('cancel')}
            </Button>
            <Button
              type="button"
              variant="destructive"
              disabled={deleteMutation.isPending}
              onClick={() => deleteMutation.mutate()}
            >
              {t('workspaceDeleteConfirm')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
