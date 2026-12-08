package domain

import "time"

// Dunning's steps (data model §6, task 9.8).
const (
	StepReminderBefore = "reminder_before"
	StepDue            = "due"
	StepOverdue        = "overdue"
	StepReminderAfter  = "reminder_after"
	StepFinalNotice    = "final_notice"
	StepSuspend        = "suspend_assets"
)

// DunningDays are the pack's days around the due date for each step.
type DunningDays struct {
	ReminderBefore, ReminderAfter, FinalNotice, SuspendAfter int
}

// ScheduledStep is one step and when it runs.
type ScheduledStep struct {
	Step string
	At   time.Time
}

// reminderHour is when a step runs, in the client's zone (your answer
// of 7 Dec): a reminder arrives in the morning, never at night.
const reminderHour = 9

// DunningSchedule is an invoice's steps (task 9.8, your answers of 7
// Dec): on days counted from the due date's day in the client's zone,
// each at 09:00 there; the invoice is overdue from the start of the day
// after its due date. Times are UTC, in step order.
func DunningSchedule(dueAt time.Time, loc *time.Location, d DunningDays) []ScheduledStep {
	day := dueAt.In(loc)
	y, m, dd := day.Date()
	at := func(offset, hour int) time.Time { return time.Date(y, m, dd+offset, hour, 0, 0, 0, loc).UTC() }
	return []ScheduledStep{
		{Step: StepReminderBefore, At: at(-d.ReminderBefore, reminderHour)},
		{Step: StepDue, At: at(0, reminderHour)},
		{Step: StepOverdue, At: at(1, 0)},
		{Step: StepReminderAfter, At: at(d.ReminderAfter, reminderHour)},
		{Step: StepFinalNotice, At: at(d.FinalNotice, reminderHour)},
		{Step: StepSuspend, At: at(d.SuspendAfter, reminderHour)},
	}
}

// SendsReminder says whether a step emails the client.
func SendsReminder(step string) bool {
	return step == StepReminderBefore || step == StepDue || step == StepReminderAfter || step == StepFinalNotice
}

// RetriesAutoPay says whether a step tries auto-pay again first (your
// answer of 7 Dec: on the due date and at the final notice).
func RetriesAutoPay(step string) bool { return step == StepDue || step == StepFinalNotice }

// Dunned says whether an invoice kind is chased: rental, one-off and
// usage invoices; never a top-up request, which simply lapses.
func Dunned(kind string) bool { return kind == "recurring" || kind == "one_off" || kind == "usage" }

// DueSteps splits the steps due at once (in step order) into those that
// run and the reminders superseded by a later one: only the latest
// reminder is sent; the overdue change and the suspension always run.
func DueSteps(due []string) (run, superseded []string) {
	last := -1
	for i, s := range due {
		if SendsReminder(s) {
			last = i
		}
	}
	for i, s := range due {
		if SendsReminder(s) && i != last {
			superseded = append(superseded, s)
			continue
		}
		run = append(run, s)
	}
	return run, superseded
}
