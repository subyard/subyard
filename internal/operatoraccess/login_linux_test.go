package operatoraccess

import "testing"

func TestLoginPendingNeedsAMembershipTheLoginLacks(t *testing.T) {
	for _, test := range []struct {
		granted []string
		active  []int
		want    bool
	}{
		{[]string{"1000", "990"}, []int{1000}, true},
		{[]string{"1000", "990"}, []int{1000, 990}, false},
		{[]string{"1000"}, []int{1000}, false},
	} {
		if got := loginPending("990", test.granted, test.active); got != test.want {
			t.Errorf("granted=%v active=%v: %t", test.granted, test.active, got)
		}
	}
}
