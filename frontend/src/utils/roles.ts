/**
 * Role helpers shared by frontend stores, layouts and views.
 *
 * The backend keeps two administrator roles: the upstream "admin" role and the
 * legacy "super_admin" role that databases created by this fork still carry.
 * Both must be treated as staff so the panel keeps working after upstream syncs.
 */

export const SUPER_ADMIN_ROLE = 'super_admin'
export const ADMIN_ROLE = 'admin'
export const USER_ROLE = 'user'

export function isSuperAdminRole(role?: string | null): boolean {
  return role === SUPER_ADMIN_ROLE
}

export function isStaffRole(role?: string | null): boolean {
  return role === ADMIN_ROLE || role === SUPER_ADMIN_ROLE
}
