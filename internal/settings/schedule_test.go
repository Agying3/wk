package settings

import "testing"

func TestScheduleDisabledInvalidAndFreshDefaults(t *testing.T) {
	s := DefaultSchedule()
	s.TravelHours = []int{99}
	s.TravelEnabled = false
	if err := s.Validate(); err != nil {
		t.Fatal("disabled legacy placeholder must remain loadable")
	}
	s.TravelEnabled = true
	if err := s.Validate(); err == nil {
		t.Fatal("reenabling invalid hours must fail")
	}
	a, b := DefaultSchedule(), DefaultSchedule()
	a.CheckinHours[0] = 1
	if b.CheckinHours[0] != 9 {
		t.Fatal("schedule defaults share mutable slices")
	}
	s.TravelHours = []int{}
	s = s.ResolvedHours()
	if len(s.TravelHours) != 2 || s.TravelHours[0] != 9 || s.TravelEnabled != true {
		t.Fatal("empty hours did not resolve to restart defaults")
	}
}
