import { queryOptions, type QueryClient } from '@tanstack/react-query'
import { z } from 'zod'
import { authKey, type AuthState } from './auth'
import { getNumberFormat } from './intl'
import { request } from './request'

const rate = z.number().int().nonnegative().max(1_000_000_000_000)
const catalogSchema = z.object({
  unit: z.literal('micro_usd_per_million_tokens'),
  updated_at: z.number().int().nonnegative().optional().default(0),
  prices: z.array(
    z.object({
      model: z.string().min(1),
      input: rate,
      cached: rate,
      output: rate,
      source: z.string(),
    }),
  ),
})

export type PricingCatalog = z.infer<typeof catalogSchema>

export function pricingOptions(client: QueryClient) {
  const userID = client.getQueryData<AuthState>(authKey)?.user?.id ?? 0
  return queryOptions({
    queryKey: ['pricing', userID],
    queryFn: ({ signal }) => request('/api/pricing', catalogSchema, { signal }),
    staleTime: 5 * 60_000,
    enabled: () =>
      userID > 0 &&
      client.getQueryData<AuthState>(authKey)?.user?.id === userID,
  })
}

export function syncPricing() {
  return request('/api/pricing/refresh', catalogSchema, {
    method: 'POST',
    body: '{}',
  })
}

export function formatMicroUSD(microUSD: number, locale = 'en') {
  const usd = microUSD / 1_000_000
  const maxDecimals = usd > 0 && usd < 0.01 ? 6 : usd < 1 ? 4 : 2
  const minDecimals = usd === 0 || usd >= 0.01 ? 2 : 2
  return getNumberFormat(locale, {
    style: 'currency',
    currency: 'USD',
    currencyDisplay: 'narrowSymbol',
    minimumFractionDigits: minDecimals,
    maximumFractionDigits: maxDecimals,
  }).format(usd)
}
