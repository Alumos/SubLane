import { describe, expect, it } from 'vitest'
import { mergeImportFiles, parseImportPayload } from './import-parser'

function makeJWT(payload: Record<string, unknown>) {
  const header = btoa(JSON.stringify({ alg: 'none' }))
  const body = btoa(JSON.stringify(payload))
    .replace(/\+/g, '-')
    .replace(/\//g, '_')
    .replace(/=+$/g, '')
  return `${header}.${body}.sig`
}

describe('import-parser', () => {
  it('detects CPA codex single account and auto-fills email name', () => {
    const res = parseImportPayload(
      JSON.stringify({
        type: 'codex',
        email: 'cpa@example.test',
        account_id: 'org-cpa-1',
        access_token: 'access-1',
        refresh_token: 'rt-1',
        plan_type: 'team',
        expired: 1893456000,
      }),
      'codex',
    )
    expect(res.error).toBeUndefined()
    expect(res.isBatch).toBe(false)
    expect(res.items).toHaveLength(1)
    expect(res.items[0]).toMatchObject({
      provider: 'codex',
      format: 'cpa',
      name: 'cpa@example.test',
      email: 'cpa@example.test',
      plan: 'team',
      needsRefresh: false,
      selected: true,
    })
  })

  it('extracts Sub2API export envelope with mixed providers, partial tokens, and skipped API keys', () => {
    const accessJWT = makeJWT({
      'https://api.openai.com/profile': { email: 'jwt@example.test' },
      'https://api.openai.com/auth': {
        chatgpt_account_id: 'org-jwt',
        chatgpt_plan_type: 'plus',
      },
    })
    const res = parseImportPayload(
      JSON.stringify({
        type: 'sub2api-data',
        accounts: [
          {
            name: 'Sub2 Codex',
            platform: 'openai',
            type: 'oauth',
            credentials: {
              access_token: accessJWT,
              refresh_token: 'rt-sub2-1',
            },
          },
          {
            name: 'Sub2 Partial',
            platform: 'openai',
            type: 'oauth',
            credentials: {
              refresh_token: 'rt-only-2',
            },
          },
          {
            name: 'Sub2 API Key',
            platform: 'openai',
            type: 'api_key',
            credentials: {
              api_key: 'sk-test-key',
            },
          },
          {
            name: 'Sub2 Claude',
            platform: 'anthropic',
            type: 'oauth',
            credentials: {
              refresh_token: 'sk-ant-ort01-1',
            },
          },
        ],
      }),
      'codex',
    )
    expect(res.error).toBeUndefined()
    expect(res.isBatch).toBe(true)
    expect(res.items).toHaveLength(4)
    expect(res.items[0]).toMatchObject({
      provider: 'codex',
      format: 'sub2',
      email: 'jwt@example.test',
      plan: 'plus',
      needsRefresh: false,
      selected: true,
    })
    expect(res.items[1]).toMatchObject({
      provider: 'codex',
      needsRefresh: true,
      selected: true,
    })
    expect(res.items[2]).toMatchObject({
      selected: false,
      unsupportedReason: 'api_key',
    })
    expect(res.items[3]).toMatchObject({
      provider: 'claude',
      needsRefresh: true,
      selected: true,
    })
  })

  it('merges multiple CPA JSON files into a batch preview', () => {
    const res = mergeImportFiles(
      [
        {
          name: 'codex-seat-1.json',
          content: JSON.stringify({
            type: 'codex',
            refresh_token: 'rt-a',
            access_token: 'at-a',
            account_id: 'org-a',
          }),
        },
        {
          name: 'claude-seat-2.json',
          content: JSON.stringify({
            type: 'claude',
            refresh_token: 'sk-ant-ort01-b',
            email: 'claude@example.test',
          }),
        },
      ],
      'codex',
    )
    expect(res.error).toBeUndefined()
    expect(res.isBatch).toBe(true)
    expect(res.items).toHaveLength(2)
    expect(res.items[0].name).toBe('codex-seat-1')
    expect(res.items[1].provider).toBe('claude')
    expect(res.items[1].needsRefresh).toBe(true)
  })
})
