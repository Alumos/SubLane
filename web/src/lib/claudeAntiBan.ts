import { z } from 'zod'
import { request } from './request'

const egressTraceSchema = z.object({
  ok: z.boolean().default(false),
  ip: z.string().default(''),
  loc: z.string().default(''),
  colo: z.string().default(''),
  tls: z.string().default(''),
  sni: z.string().default(''),
  warp: z.string().default(''),
  err: z.string().default(''),
})

export const egressReportSchema = z.object({
  proxy_key: z.string().default(''),
  proxy_id: z.string().default(''),
  proxy_name: z.string().default(''),
  proxy_configured: z.boolean().default(false),
  direct: egressTraceSchema.default(() => ({
    ok: false,
    ip: '',
    loc: '',
    colo: '',
    tls: '',
    sni: '',
    warp: '',
    err: '',
  })),
  proxied: egressTraceSchema.default(() => ({
    ok: false,
    ip: '',
    loc: '',
    colo: '',
    tls: '',
    sni: '',
    warp: '',
    err: '',
  })),
  observed: egressTraceSchema.default(() => ({
    ok: false,
    ip: '',
    loc: '',
    colo: '',
    tls: '',
    sni: '',
    warp: '',
    err: '',
  })),
  conclusive: z.boolean().default(false),
  proxy_ignored: z.boolean().default(false),
  ip_drifted: z.boolean().default(false),
  verdict: z.enum(['ok', 'warn', 'fatal', 'unknown']).default('unknown'),
  reason: z.string().default(''),
  checked_at: z.number().int().nonnegative().default(0),
})

export const claudeModelLimitSchema = z.object({
  context: z.number().int().positive(),
  max_output: z.number().int().nonnegative().default(0),
})

export const claudeAntiBanConfigSchema = z.object({
  attribution_header: z.boolean().default(true),
  entrypoint: z.string().default('cli'),
  device_id_mode: z.enum(['per-account', 'shared']).default('per-account'),
  shared_device_id: z.string().default(''),
  rewrite_user_id: z.enum(['off', 'device', 'full']).default('device'),
  session_id_ttl_sec: z.number().int().nonnegative().default(21600),
  default_key_mode: z
    .enum(['passthrough', 'claude_code'])
    .default('passthrough'),
  key_policies: z
    .record(z.string(), z.enum(['passthrough', 'claude_code']))
    .optional(),
  header_mode: z.enum(['union', 'canonical', 'off']).default('union'),
  stego_mode: z.enum(['strip', 'block', 'log', 'off']).default('strip'),
  identity_mode: z.enum(['block', 'log', 'off']).default('block'),
  context_headroom: z.number().min(0).max(0.5).default(0.05),
  image_max_tokens: z.number().int().positive().default(1600),
  model_limits: z.record(z.string(), claudeModelLimitSchema).optional(),
  egress_guard_mode: z.enum(['block', 'warn', 'off']).default('block'),
  blocked_regions: z
    .array(z.string())
    .default(['CN', 'RU', 'IR', 'KP', 'SY', 'CU']),
  allowed_regions: z.array(z.string()).default([]),
  token_auto_refresh: z.boolean().default(true),
  token_refresh_lead_sec: z.number().int().positive().default(600),
  token_keepalive_sec: z.number().int().positive().default(604800),
})

export const claudeAntiBanResponseSchema = z.object({
  config: claudeAntiBanConfigSchema.default(() =>
    claudeAntiBanConfigSchema.parse({}),
  ),
  egress: z.record(z.string(), egressReportSchema).default({}),
})

export type ClaudeAntiBanConfig = z.infer<typeof claudeAntiBanConfigSchema>
export type EgressReport = z.infer<typeof egressReportSchema>
export type ClaudeAntiBanResponse = z.infer<typeof claudeAntiBanResponseSchema>

export function fetchClaudeAntiBan() {
  return request('/api/settings/claude-antiban', claudeAntiBanResponseSchema)
}

export function saveClaudeAntiBan(config: ClaudeAntiBanConfig) {
  return request('/api/settings/claude-antiban', claudeAntiBanResponseSchema, {
    method: 'PUT',
    body: JSON.stringify(config),
  })
}

export function runClaudeEgressCheck(proxyID?: string) {
  return request(
    '/api/settings/claude-antiban/egress-check',
    claudeAntiBanResponseSchema,
    {
      method: 'POST',
      body: JSON.stringify(proxyID ? { proxy_id: proxyID } : {}),
    },
  )
}
