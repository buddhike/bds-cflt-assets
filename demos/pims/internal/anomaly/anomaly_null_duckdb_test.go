package anomaly

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"pims/internal/history"
)

// A patient recorded CONFIRMED with no confirmation time is not confirmed as of any time: the check counts them
// and lists them, instead of letting NULL drop them from both.
func TestAConfirmedAppointmentWithNoTimeIsListedAsUnconfirmed(t *testing.T) {
	forBoth(t, func(t *testing.T, f *fixture) {
		day, table := f.playedDay(t, 1, true)
		at := 8*time.Hour + 30*time.Minute
		before := f.checkDay(t, day, table, at)
		demo := before.practice(history.DemoPracticeID)
		if demo == nil || demo.Alert == nil {
			t.Fatalf("the demo practice is not flagged: %+v", demo)
		}
		script := fmt.Sprintf(`INSERT INTO %s VALUES (9999999, %d, 1, 'Dr Null', TIMESTAMP '2026-12-08 09:00:00', 'CONFIRMED', NULL);`, table, f.pool[0])
		if out, err := f.ex.ExecLimit(context.Background(), "", strings.NewReader(script), nil, 0); err != nil {
			t.Fatalf("add the row: %v\n%s", err, out)
		}
		after := f.checkDay(t, day, table, at).practice(history.DemoPracticeID)
		if after == nil || after.Alert == nil {
			t.Fatalf("the demo practice is no longer flagged: %+v", after)
		}
		a, b := before.practice(history.DemoPracticeID).Alert, after.Alert
		if b.Appointments != a.Appointments+1 || b.Confirmed != a.Confirmed || b.Unconfirmed != a.Unconfirmed+1 || len(b.Patients) != len(a.Patients)+1 {
			t.Errorf("before: %d appointments, %d confirmed, %d unconfirmed, %d listed; after the row: %d, %d, %d, %d",
				a.Appointments, a.Confirmed, a.Unconfirmed, len(a.Patients), b.Appointments, b.Confirmed, b.Unconfirmed, len(b.Patients))
		}
		found := false
		for _, p := range b.Patients {
			found = found || p.Provider == "Dr Null"
		}
		if !found {
			t.Error("the patient with no confirmation time is not in the list")
		}
	})
}
