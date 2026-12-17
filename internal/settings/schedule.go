package settings

import "fmt"

// Schedule is a persisted/effective schedule snapshot; PATCH presence is kept
// in the separate HTTP patch type. Empty hours retain scheduler defaults.
type Schedule struct {
	CheckinHours          []int `json:"checkin_hours"`
	TravelHours           []int `json:"travel_hours"`
	ActivityHours         []int `json:"activity_hours"`
	KeepaliveHours        []int `json:"keepalive_hours"`
	BlackcatHours         []int `json:"blackcat_hours"`
	CheckinEnabled        bool  `json:"checkin_enabled"`
	TravelEnabled         bool  `json:"travel_enabled"`
	ActivityEnabled       bool  `json:"activity_enabled"`
	KeepaliveEnabled      bool  `json:"keepalive_enabled"`
	BlackcatEnabled       bool  `json:"blackcat_enabled"`
	AutoenrollGrowthTasks bool  `json:"autoenroll_growth_tasks"`
}

func DefaultSchedule() Schedule {
	return Schedule{
		CheckinHours: []int{9, 21}, TravelHours: []int{9, 21}, ActivityHours: []int{10}, KeepaliveHours: []int{22}, BlackcatHours: []int{23},
		CheckinEnabled: true, TravelEnabled: true, ActivityEnabled: true, KeepaliveEnabled: true, BlackcatEnabled: true,
	}
}

// ResolvedHours matches scheduler startup semantics for absent, null or empty
// hour lists. The saved document still retains the caller's original array.
func (s Schedule) ResolvedHours() Schedule {
	d := DefaultSchedule()
	if len(s.CheckinHours) == 0 {
		s.CheckinHours = d.CheckinHours
	}
	if len(s.TravelHours) == 0 {
		s.TravelHours = d.TravelHours
	}
	if len(s.ActivityHours) == 0 {
		s.ActivityHours = d.ActivityHours
	}
	if len(s.KeepaliveHours) == 0 {
		s.KeepaliveHours = d.KeepaliveHours
	}
	if len(s.BlackcatHours) == 0 {
		s.BlackcatHours = d.BlackcatHours
	}
	return s
}
func (s Schedule) Validate() error {
	for _, field := range []struct {
		name    string
		hours   []int
		enabled bool
	}{
		{"checkin_hours", s.CheckinHours, s.CheckinEnabled}, {"travel_hours", s.TravelHours, s.TravelEnabled},
		{"activity_hours", s.ActivityHours, s.ActivityEnabled}, {"keepalive_hours", s.KeepaliveHours, s.KeepaliveEnabled}, {"blackcat_hours", s.BlackcatHours, s.BlackcatEnabled},
	} {
		if field.enabled {
			for _, h := range field.hours {
				if h < 0 || h > 23 {
					return fmt.Errorf("schedule.%s: 小时必须在 0-23 之间（got %d）", field.name, h)
				}
			}
		}
	}
	return nil
}
