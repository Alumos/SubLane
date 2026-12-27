import type { SubscriptionProvider } from './accounts'

export type ImportSourceFormat = 'codex' | 'cpa' | 'sub2'

export type PreviewImportItem = {
  key: string
  raw: string
  name: string
  email: string
  plan: string
  provider: SubscriptionProvider
  providerDetected: boolean
  format: ImportSourceFormat
  needsRefresh: boolean
  selected: boolean
  unsupportedReason?: 'api_key' | 'invalid'
}

export type ParsePreviewResult = {
  items: PreviewImportItem[]
  isBatch: boolean
  error?: 'json' | 'empty' | 'limit'
}

const MAX_BATCH_ITEMS = 100

function isRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === 'object' && !Array.isArray(value)
}

function asString(value: unknown): string {
  return typeof value === 'string' ? value.trim() : ''
}

function decodeJWTPayload(token: string): Record<string, unknown> | null {
  const parts = token.split('.')
  if (parts.length !== 3 || !parts[1]) return null
  try {
    const normalized = parts[1].replace(/-/g, '+').replace(/_/g, '/')
    const padded = normalized.padEnd(
      normalized.length + ((4 - (normalized.length % 4)) % 4),
      '=',
    )
    const decoded = atob(padded)
    const parsed: unknown = JSON.parse(decoded)
    return isRecord(parsed) ? parsed : null
  } catch {
    return null
  }
}

function jwtInfo(token: string): {
  accountID: string
  email: string
  plan: string
  subject: string
} {
  const payload = decodeJWTPayload(token)
  if (!payload) return { accountID: '', email: '', plan: '', subject: '' }
  const auth = isRecord(payload['https://api.openai.com/auth'])
    ? payload['https://api.openai.com/auth']
    : null
  const profile = isRecord(payload['https://api.openai.com/profile'])
    ? payload['https://api.openai.com/profile']
    : null
  return {
    accountID: auth ? asString(auth.chatgpt_account_id) : '',
    email: asString(payload.email) || (profile ? asString(profile.email) : ''),
    plan: auth ? asString(auth.chatgpt_plan_type) : '',
    subject: asString(payload.sub),
  }
}

function firstStringFrom(
  sources: (Record<string, unknown> | null)[],
  keys: string[],
): string {
  for (const source of sources) {
    if (!source) continue
    for (const key of keys) {
      const value = asString(source[key])
      if (value) return value
    }
  }
  return ''
}

function hasAPIKey(obj: Record<string, unknown> | null): boolean {
  if (!obj) return false
  return Boolean(
    asString(obj.OPENAI_API_KEY) ||
    asString(obj.api_key) ||
    asString(obj.apiKey),
  )
}

function mapProvider(
  key: string,
  value: string,
  hasOAuthShape: boolean,
): {
  provider?: SubscriptionProvider
  isGenericOAuth?: boolean
  rejected?: boolean
} {
  switch (value.toLowerCase()) {
    case 'api_key':
    case 'apikey':
    case 'api-key':
    case 'openai-api-key':
    case 'setup-token':
    case 'setup_token':
    case 'console':
      return { rejected: true }
    case 'oauth':
    case 'oauth2':
    case 'session':
    case 'subscription':
      return key === 'type' ? { isGenericOAuth: true } : { rejected: true }
    case 'codex':
    case 'chatgpt':
    case 'chatgpt-codex':
      return { provider: 'codex' }
    case 'openai':
      return key === 'platform' || hasOAuthShape
        ? { provider: 'codex' }
        : { rejected: true }
    case 'claude':
    case 'anthropic':
      return { provider: 'claude' }
    case 'antigravity':
      return { provider: 'antigravity' }
    case 'xai':
    case 'grok':
      return { provider: 'xai' }
    default:
      return { rejected: true }
  }
}

function sanitizeAutoName(candidates: string[]): string {
  for (const candidate of candidates) {
    const cleaned = Array.from(candidate.trim())
      .filter((ch) => {
        const code = ch.charCodeAt(0)
        return code >= 32 && code !== 127
      })
      .join('')
      .trim()
    if (!cleaned) continue
    return Array.from(cleaned).slice(0, 64).join('').trim()
  }
  return ''
}

function parseSingleObject(
  obj: Record<string, unknown>,
  defaultProvider: SubscriptionProvider,
  index: number,
  fileStem = '',
): PreviewImportItem {
  const creds = isRecord(obj.credentials) ? obj.credentials : null
  const tokens = isRecord(obj.tokens) ? obj.tokens : null
  const extra = isRecord(obj.extra) ? obj.extra : null
  const authMode = asString(obj.auth_mode)
  const authKind =
    asString(obj.auth_kind) || (creds ? asString(creds.auth_kind) : '')
  let hasOAuthShape =
    Boolean(creds) ||
    Boolean(tokens) ||
    authMode.toLowerCase() === 'chatgpt' ||
    authMode.toLowerCase() === 'oauth'

  const format: ImportSourceFormat =
    creds ||
    asString(obj.platform) ||
    asString(obj.type).toLowerCase() === 'oauth'
      ? 'sub2'
      : tokens || authMode.toLowerCase() === 'chatgpt'
        ? 'codex'
        : 'cpa'

  const sources = [creds, tokens, obj, extra]
  const accessToken = firstStringFrom(sources, ['access_token', 'accessToken'])
  const refreshToken = firstStringFrom(sources, [
    'refresh_token',
    'refreshToken',
  ])
  const idToken = firstStringFrom(sources, ['id_token', 'idToken'])
  let accountID = firstStringFrom(sources, [
    'account_id',
    'accountId',
    'chatgpt_account_id',
    'chatgptAccountId',
  ])
  let email = firstStringFrom(sources, ['email'])
  let plan = firstStringFrom(sources, [
    'plan',
    'plan_type',
    'chatgpt_plan_type',
    'planType',
    'chatgptPlanType',
  ])
  const rawName = firstStringFrom([obj, extra], ['name'])
  const accountUUID = firstStringFrom(sources, ['account_uuid', 'accountUuid'])
  const sub = firstStringFrom(sources, ['sub'])

  let unsupportedReason: 'api_key' | 'invalid' | undefined
  if (
    hasAPIKey(obj) ||
    hasAPIKey(creds) ||
    hasAPIKey(tokens) ||
    (authMode && !['chatgpt', 'oauth'].includes(authMode.toLowerCase())) ||
    (authKind && authKind.toLowerCase() !== 'oauth')
  ) {
    unsupportedReason = 'api_key'
  }

  let detected: SubscriptionProvider | undefined
  const hints: { key: string; value: string }[] = []
  for (const src of [obj, creds]) {
    if (!src) continue
    for (const key of ['type', 'platform', 'provider']) {
      const val = asString(src[key])
      if (val) hints.push({ key, value: val })
    }
  }
  for (const hint of hints) {
    const mapped = mapProvider(hint.key, hint.value, hasOAuthShape)
    if (mapped.isGenericOAuth) {
      hasOAuthShape = true
      continue
    }
    if (mapped.rejected) {
      unsupportedReason = [
        'api_key',
        'apikey',
        'api-key',
        'openai-api-key',
        'setup-token',
        'setup_token',
        'console',
      ].includes(hint.value.toLowerCase())
        ? 'api_key'
        : 'invalid'
      break
    }
    if (mapped.provider) {
      if (detected && detected !== mapped.provider) {
        unsupportedReason = 'invalid'
        break
      }
      detected = mapped.provider
    }
  }
  if (!detected && !unsupportedReason) {
    for (const hint of hints) {
      if (hint.value.toLowerCase() === 'openai' && hasOAuthShape) {
        detected = 'codex'
      }
    }
  }

  const provider = detected ?? defaultProvider
  if (provider === 'codex') {
    const idClaims = jwtInfo(idToken)
    const accessClaims = jwtInfo(accessToken)
    if (!accountID) accountID = idClaims.accountID || accessClaims.accountID
    if (!email) email = idClaims.email || accessClaims.email
    if (!plan) plan = idClaims.plan || accessClaims.plan
  } else if (provider === 'claude') {
    if (!accountID) accountID = accountUUID || email.toLowerCase()
  } else if (provider === 'antigravity') {
    if (!accountID) accountID = email.toLowerCase()
  } else if (provider === 'xai') {
    const idClaims = jwtInfo(idToken)
    if (!email) email = idClaims.email
    if (!accountID) accountID = idClaims.subject || sub
  }

  if (!unsupportedReason && !refreshToken) {
    unsupportedReason = 'invalid'
  }
  const needsRefresh =
    !unsupportedReason && Boolean(refreshToken) && (!accessToken || !accountID)
  const name = sanitizeAutoName([rawName, email, fileStem, accountID, provider])

  return {
    key: `${index}-${name}-${provider}-${refreshToken.slice(0, 8)}`,
    raw: JSON.stringify(obj),
    name,
    email,
    plan,
    provider,
    providerDetected: Boolean(detected),
    format,
    needsRefresh,
    selected: !unsupportedReason,
    unsupportedReason,
  }
}

export function parseImportPayload(
  rawText: string,
  defaultProvider: SubscriptionProvider,
  fileStem = '',
): ParsePreviewResult {
  const trimmed = rawText.trim()
  if (!trimmed) return { items: [], isBatch: false, error: 'empty' }
  let parsed: unknown
  try {
    parsed = JSON.parse(trimmed)
  } catch {
    return { items: [], isBatch: false, error: 'json' }
  }

  if (Array.isArray(parsed)) {
    if (parsed.length === 0) return { items: [], isBatch: true, error: 'json' }
    if (parsed.length > MAX_BATCH_ITEMS)
      return { items: [], isBatch: true, error: 'limit' }
    const items: PreviewImportItem[] = []
    for (let i = 0; i < parsed.length; i++) {
      const entry = parsed[i]
      if (!isRecord(entry)) {
        return { items: [], isBatch: true, error: 'json' }
      }
      items.push(parseSingleObject(entry, defaultProvider, i))
    }
    return { items, isBatch: true }
  }

  if (!isRecord(parsed)) {
    return { items: [], isBatch: false, error: 'json' }
  }

  if (Array.isArray(parsed.accounts)) {
    if (parsed.accounts.length === 0)
      return { items: [], isBatch: true, error: 'json' }
    if (parsed.accounts.length > MAX_BATCH_ITEMS)
      return { items: [], isBatch: true, error: 'limit' }
    const items: PreviewImportItem[] = []
    for (let i = 0; i < parsed.accounts.length; i++) {
      const entry = parsed.accounts[i]
      if (!isRecord(entry)) {
        return { items: [], isBatch: true, error: 'json' }
      }
      items.push(parseSingleObject(entry, defaultProvider, i))
    }
    return { items, isBatch: true }
  }

  return {
    items: [parseSingleObject(parsed, defaultProvider, 0, fileStem)],
    isBatch: false,
  }
}

export function mergeImportFiles(
  files: { name: string; content: string }[],
  defaultProvider: SubscriptionProvider,
): ParsePreviewResult {
  const combined: PreviewImportItem[] = []
  let sawBatch = files.length > 1
  for (const file of files) {
    const stem = file.name.replace(/\.json$/i, '')
    const result = parseImportPayload(file.content, defaultProvider, stem)
    if (result.error) return result
    if (result.isBatch) sawBatch = true
    for (const item of result.items) {
      combined.push({ ...item, key: `${combined.length}-${item.key}` })
    }
    if (combined.length > MAX_BATCH_ITEMS) {
      return { items: [], isBatch: true, error: 'limit' }
    }
  }
  return { items: combined, isBatch: sawBatch || combined.length > 1 }
}
