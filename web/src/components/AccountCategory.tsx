import { useState, type FormEvent } from 'react'
import { useMutation } from '@tanstack/react-query'
import { LoaderCircle } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import {
  accountErrorKey,
  setAccountCategory,
  type Account,
} from '@/lib/accounts'
import { Button } from './ui/Button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from './ui/Dialog'
import { Input } from './ui/Input'

type Props = {
  account: Account
  categories: string[]
  onClose: () => void
  onSaved: () => Promise<void>
}

export function AccountCategory({
  account,
  categories,
  onClose,
  onSaved,
}: Props) {
  const { t } = useTranslation()
  const [category, setCategory] = useState(account.category)
  const [invalid, setInvalid] = useState(false)
  const mutation = useMutation({
    mutationFn: setAccountCategory,
    onSuccess: async () => {
      await onSaved()
      onClose()
    },
  })

  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (mutation.isPending) return
    const trimmed = category.trim()
    const valid = Array.from(trimmed).length <= 32
    setInvalid(!valid)
    if (valid) {
      mutation.mutate({ id: account.id, category: trimmed })
    }
  }

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !mutation.isPending) onClose()
      }}
    >
      <DialogContent
        showCloseButton={false}
        onInteractOutside={(event) => {
          if (mutation.isPending) event.preventDefault()
        }}
        onEscapeKeyDown={(event) => {
          if (mutation.isPending) event.preventDefault()
        }}
      >
        <DialogHeader>
          <DialogTitle>{t('accountCategoryAction')}</DialogTitle>
          <DialogDescription>
            {account.name} · {t('accountCategoryDescription')}
          </DialogDescription>
        </DialogHeader>
        <form className="space-y-4" onSubmit={submit} noValidate>
          <div className="space-y-2">
            <label htmlFor="account-category" className="text-sm font-medium">
              {t('accountCategory')}
            </label>
            <Input
              id="account-category"
              value={category}
              maxLength={64}
              placeholder={t('accountCategoryPlaceholder')}
              onChange={(event) => {
                setCategory(event.target.value)
                setInvalid(false)
              }}
              disabled={mutation.isPending}
              aria-invalid={invalid}
            />
            {invalid && (
              <p role="alert" className="text-sm text-error">
                {t('accountCategorySaveFailed')}
              </p>
            )}
          </div>
          {categories.length > 0 && (
            <div className="space-y-2">
              <p className="text-xs font-medium text-muted-foreground">
                {t('accountCategoryExisting')}
              </p>
              <div className="flex flex-wrap gap-1.5">
                {categories.map((item) => {
                  const active = category.trim() === item
                  return (
                    <button
                      key={item}
                      type="button"
                      disabled={mutation.isPending}
                      aria-pressed={active}
                      onClick={() => {
                        setCategory(item)
                        setInvalid(false)
                      }}
                      className={`rounded-md border px-2.5 py-1 text-xs transition-colors ${
                        active
                          ? 'border-primary bg-primary text-primary-foreground'
                          : 'border-border bg-background text-foreground hover:bg-muted'
                      }`}
                    >
                      {item}
                    </button>
                  )
                })}
              </div>
            </div>
          )}
          {mutation.isError && (
            <p role="alert" className="text-sm text-error">
              {t(accountErrorKey(mutation.error))}
            </p>
          )}
          <DialogFooter className="flex-wrap gap-2">
            {account.category && (
              <Button
                type="button"
                variant="outline"
                className="sm:mr-auto"
                disabled={mutation.isPending}
                onClick={() =>
                  mutation.mutate({ id: account.id, category: '' })
                }
              >
                {t('accountCategoryClear')}
              </Button>
            )}
            <Button
              type="button"
              variant="outline"
              onClick={onClose}
              disabled={mutation.isPending}
            >
              {t('cancel')}
            </Button>
            <Button type="submit" disabled={mutation.isPending}>
              {mutation.isPending && (
                <LoaderCircle
                  aria-hidden="true"
                  className="motion-safe:animate-spin"
                />
              )}
              {t('accountCategorySave')}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
