package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"workbuddy2api/internal/settings"
)

func TestSettingsScheduleLoadKeepsLegacyDefaultsAndPresence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"schedule":{"travel_enabled":false,"travel_hours":[99],"keepalive_hours":[],"autoenroll_growth_tasks":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	d := settings.DefaultSchedule()
	if !reflect.DeepEqual(c.Schedule.CheckinHours, d.CheckinHours) || !reflect.DeepEqual(c.Schedule.TravelHours, []int{99}) || c.ScheduleEnabled.Travel || !c.ScheduleEnabled.Checkin || len(c.Schedule.KeepaliveHours) != 0 || !c.ScheduleEnabled.AutoenrollGrowthTasks {
		t.Fatal("settings extraction changed load defaults or explicit presence")
	}
	if c.HasScheduleEnabled["travel_enabled"] || !c.HasScheduleEnabled["autoenroll_growth_tasks"] {
		t.Fatal("explicit enable probe was lost")
	}
	if err := os.WriteFile(path, []byte(`{"schedule":{"travel_enabled":true,"travel_hours":[99]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("enabled invalid schedule was accepted on restart")
	}
}

func TestSettingsReloadReappliesEnvironmentAfterHotSavedBodyLimit(t *testing.T) {
	t.Setenv("WB2A_MAX_REQUEST_BODY_MB", "12")
	t.Setenv("WB2A_MAX_REQUEST_BODY_MIB", "17")
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"max_request_body_mb":16,"max_request_body_mib":7}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxRequestBodyMB != 12 {
		t.Fatal("restart no longer applies current-key environment override")
	}
	t.Setenv("WB2A_MAX_REQUEST_BODY_MB", "")
	c, err = Load(path)
	if err != nil || c.MaxRequestBodyMB != 17 {
		t.Fatal("legacy environment override precedence changed")
	}
	t.Setenv("WB2A_MAX_REQUEST_BODY_MIB", "")
	c, err = Load(path)
	if err != nil || c.MaxRequestBodyMB != 16 {
		t.Fatal("file current key no longer wins over legacy alias")
	}
}
