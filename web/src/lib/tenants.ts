import { queryOptions } from '@tanstack/react-query'
import { z } from 'zod'
import { request } from './request'

const tenantSchema = z.object({
  id: z.number().int().positive(),
  name: z.string().min(1).max(64),
  status: z.enum(['active', 'suspended']),
  role: z.enum(['owner', 'admin', 'member']).optional(),
  can_manage: z.boolean().optional().default(false),
  can_delete: z.boolean().optional().default(false),
})

export type Tenant = z.infer<typeof tenantSchema>

export const tenantsOptions = queryOptions({
  queryKey: ['tenants'],
  // Workspace recovery must work even when the selected workspace has no active membership.
  enabled: true,
  queryFn: ({ signal }) =>
    request(
      '/api/workspaces',
      z.object({ tenants: z.array(tenantSchema).max(100) }),
      {
        signal,
      },
    ),
})

export function createWorkspace(input: { name: string }) {
  return request('/api/workspaces', tenantSchema, {
    method: 'POST',
    body: JSON.stringify(input),
  })
}

export function renameWorkspace(id: number, input: { name: string }) {
  return request(`/api/workspaces/${id}`, tenantSchema, {
    method: 'PATCH',
    body: JSON.stringify(input),
  })
}

export function deleteWorkspace(id: number) {
  return request(`/api/workspaces/${id}`, z.undefined(), {
    method: 'DELETE',
  })
}
