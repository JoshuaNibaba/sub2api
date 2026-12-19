package domain

import "testing"

func TestIsStaffRole(t *testing.T) {
	cases := []struct {
		role string
		want bool
	}{
		{RoleAdmin, true},
		{RoleSuperAdmin, true},
		{RoleUser, false},
		{"enterprise_user", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsStaffRole(tc.role); got != tc.want {
			t.Errorf("IsStaffRole(%q) = %v, want %v", tc.role, got, tc.want)
		}
	}
}

func TestIsSuperAdminRole(t *testing.T) {
	if !IsSuperAdminRole(RoleSuperAdmin) {
		t.Errorf("IsSuperAdminRole(%q) = false, want true", RoleSuperAdmin)
	}
	if IsSuperAdminRole(RoleAdmin) {
		t.Errorf("IsSuperAdminRole(%q) = true, want false", RoleAdmin)
	}
}
