package domain_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

var keDunning = domain.DunningDays{ReminderBefore: 3, ReminderAfter: 3, FinalNotice: 7, SuspendAfter: 14}

// TestDunningSchedule: KE's steps around an invoice due on 15 Dec in
// Nairobi (task 9.8, your answers of 7 Dec): each at 09:00 local on its
// day, overdue at the start of the day after the due date.
func TestDunningSchedule(t *testing.T) {
	nbo, _ := time.LoadLocation("Africa/Nairobi")
	at := func(d int, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, nbo).UTC() }
	// Due late on the 15th in Nairobi (20:59 UTC): its day is the 15th.
	due := time.Date(2026, 12, 15, 20, 59, 0, 0, time.UTC)
	got := domain.DunningSchedule(due, nbo, keDunning)
	want := []domain.ScheduledStep{
		{Step: domain.StepReminderBefore, At: at(12, 9)},
		{Step: domain.StepDue, At: at(15, 9)},
		{Step: domain.StepOverdue, At: at(16, 0)},
		{Step: domain.StepReminderAfter, At: at(18, 9)},
		{Step: domain.StepFinalNotice, At: at(22, 9)},
		{Step: domain.StepSuspend, At: at(29, 9)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("schedule\n got %v\nwant %v", got, want)
	}
	// 21:00 UTC on the 15th is already the 16th in Nairobi.
	if got := domain.DunningSchedule(time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC), nbo, keDunning); !got[1].At.Equal(at(16, 9)) {
		t.Fatalf("the due step for a due time past local midnight: %v", got[1].At)
	}
	// Across the year's end, in another zone with a DST change.
	la, _ := time.LoadLocation("America/Los_Angeles")
	got = domain.DunningSchedule(time.Date(2027, 3, 5, 18, 0, 0, 0, time.UTC), la, keDunning)
	if s := got[len(got)-1]; !s.At.Equal(time.Date(2027, 3, 19, 9, 0, 0, 0, la)) || s.At.Hour() != 16 {
		t.Fatalf("suspension across the DST change: %v (%v UTC)", s.At.In(la), s.At)
	}
}

// TestDueSteps: of the steps due at once, only the latest reminder is
// sent and earlier ones superseded; the overdue change and the
// suspension always run.
func TestDueSteps(t *testing.T) {
	for _, c := range []struct {
		name                 string
		due, run, superseded []string
	}{
		{"one reminder", []string{"reminder_before"}, []string{"reminder_before"}, nil},
		{"two reminders at once", []string{"reminder_before", "due"}, []string{"due"}, []string{"reminder_before"}},
		{"late: everything", []string{"reminder_before", "due", "overdue", "reminder_after", "final_notice", "suspend_assets"},
			[]string{"overdue", "final_notice", "suspend_assets"}, []string{"reminder_before", "due", "reminder_after"}},
		{"overdue alone", []string{"overdue"}, []string{"overdue"}, nil},
		{"nothing", nil, nil, nil},
	} {
		run, sup := domain.DueSteps(c.due)
		if !reflect.DeepEqual(run, c.run) || !reflect.DeepEqual(sup, c.superseded) {
			t.Errorf("%s: run %v superseded %v; want %v %v", c.name, run, sup, c.run, c.superseded)
		}
	}
}

// TestDunningRules: which steps email and retry auto-pay, and which
// invoices are chased (your answers of 7 Dec).
func TestDunningRules(t *testing.T) {
	for step, want := range map[string][2]bool{
		"reminder_before": {true, false}, "due": {true, true}, "overdue": {false, false},
		"reminder_after": {true, false}, "final_notice": {true, true}, "suspend_assets": {false, false},
	} {
		if domain.SendsReminder(step) != want[0] || domain.RetriesAutoPay(step) != want[1] {
			t.Errorf("%s: reminder %v, retry %v; want %v", step, domain.SendsReminder(step), domain.RetriesAutoPay(step), want)
		}
	}
	for kind, want := range map[string]bool{"recurring": true, "one_off": true, "usage": true, "topup_request": false} {
		if domain.Dunned(kind) != want {
			t.Errorf("%s dunned: %v", kind, !want)
		}
	}
}
