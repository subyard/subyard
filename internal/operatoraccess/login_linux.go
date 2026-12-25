package operatoraccess

import (
	"os"
	"os/user"
	"slices"
	"strconv"
)

// IncusLoginPending reports that this account is a member of the Incus
// administrator group, but its current login predates the membership.
func IncusLoginPending() bool {
	group, err := user.LookupGroup("incus-admin")
	if err != nil || os.Geteuid() == 0 {
		return false
	}
	account, err := user.Current()
	if err != nil {
		return false
	}
	granted, err := account.GroupIds()
	if err != nil {
		return false
	}
	active, err := os.Getgroups()
	if err != nil {
		return false
	}
	return loginPending(group.Gid, granted, append(active, os.Getegid()))
}

func loginPending(group string, granted []string, active []int) bool {
	return slices.Contains(granted, group) &&
		!slices.ContainsFunc(active, func(gid int) bool { return strconv.Itoa(gid) == group })
}
