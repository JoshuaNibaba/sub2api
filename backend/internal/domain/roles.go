package domain

// IsSuperAdminRole reports whether role is the owner-level administrator role
// carried over from databases created before the upstream sync.
func IsSuperAdminRole(role string) bool {
	return role == RoleSuperAdmin
}

// IsStaffRole reports whether role grants panel administrator access.
// Both "admin" and the historical "super_admin" (and any role that is allowed
// to manage the panel) count as staff.
func IsStaffRole(role string) bool {
	return role == RoleAdmin || role == RoleSuperAdmin
}
