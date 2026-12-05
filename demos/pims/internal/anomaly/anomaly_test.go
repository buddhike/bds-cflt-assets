package anomaly

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"pims/internal/query"
)

var day = time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)

func TestSQLHasNoClockOfItsOwn(t *testing.T) {
	asOf := day.Add(8*time.Hour + 12*time.Minute)
	sql := SQL(Params{Day: day, AsOf: asOf})
	for _, banned := range []string{"now()", "current_date", "current_timestamp", "today()", "CURRENT_TIME"} {
		if strings.Contains(strings.ToLower(sql), banned) {
			t.Errorf("the SQL uses %s: business times are the scenario's clock", banned)
		}
	}
	if strings.Contains(sql, "@") {
		t.Errorf("a placeholder was left in the SQL: %s", regexp.MustCompile(`@\w+`).FindString(sql))
	}
	// The as-of time, the day, the start of the baseline and every rule are literals made from the exported
	// constants and the day, not copies of their values.
	for _, want := range []string{
		fmt.Sprintf("to_seconds(%d)", int(asOf.Sub(day).Seconds())),
		"DATE '" + day.Format(time.DateOnly) + "'",
		"TIMESTAMP '" + day.AddDate(0, 0, -7*Weeks).Format(time.DateOnly) + " 00:00:00'",
		"TIMESTAMP '" + day.AddDate(0, 0, 1).Format(time.DateOnly) + " 00:00:00'",
		"< " + strconv.FormatFloat(Threshold, 'f', -1, 64) + " * baseline",
		fmt.Sprintf("n >= %d", MinBlock),
		fmt.Sprintf("days >= %d", MinBaselineDays),
		fmt.Sprintf("@ASOF + %d", int(Horizon.Seconds())),
	} {
		want = strings.ReplaceAll(want, "@ASOF", fmt.Sprint(int(asOf.Sub(day).Seconds())))
		if !strings.Contains(sql, want) {
			t.Errorf("the SQL lacks %q", want)
		}
	}
	// Every timestamp is cast to TIMESTAMP, which takes TIMESTAMP and TIMESTAMPTZ alike.
	if strings.Contains(sql, "a.scheduled_at <") || strings.Contains(sql, "a.confirmed_at <") {
		t.Error("a timestamp column is compared without a cast")
	}
	tables := regexp.MustCompile(`\{(\w+)\}`).FindAllStringSubmatch(sql, -1)
	if len(tables) == 0 {
		t.Fatal("no table placeholders")
	}
	for _, m := range tables {
		if m[1] != "appointments" && m[1] != "patients" && m[1] != "practices" {
			t.Errorf("table %s", m[1])
		}
	}
	got := Render(sql, func(t string) string { return `tableflow."lkc-1".` + t })
	if strings.Contains(got, "{") || !strings.Contains(got, `FROM tableflow."lkc-1".appointments a`) {
		t.Errorf("Render left placeholders or missed a table: %s", got)
	}
	// It is one statement: the runner returns the last result set only.
	if strings.Count(sql, ";") != 1 || !strings.HasSuffix(sql, ";") {
		t.Error("the check is one statement")
	}
}

func s(v string) *string { return &v }

var cols = []string{"kind", "practice_id", "practice", "tod", "n", "confirmed", "baseline", "baseline_days", "upcoming", "watched", "flagged", "patient", "phone", "sched_min", "provider"}

func block(practice, name, tod, n, c, base, days, up, watched, flagged string) []*string {
	b := func(v string) *string {
		if v == "" {
			return nil
		}
		return s(v)
	}
	return []*string{s("block"), s(practice), s(name), s(tod), s(n), s(c), b(base), s(days), s(up), s(watched), s(flagged), nil, nil, nil, nil}
}

func patient(practice, name, tod, who, phone, min, prov string) []*string {
	return []*string{s("patient"), s(practice), s(name), s(tod), nil, nil, nil, nil, nil, nil, nil, s(who), s(phone), s(min), s(prov)}
}

func result(rows ...[]*string) query.Result {
	return query.Result{Columns: cols, Rows: rows, TotalRows: len(rows), ElapsedMs: 12}
}

func TestParseTheAlert(t *testing.T) {
	p := Params{Day: day, AsOf: day.Add(8*time.Hour + 15*time.Minute)}
	rep, err := Parse(result(
		block("1", "Riverside", "510", "7", "6", "0.8", "20", "true", "true", "false"),
		block("1", "Riverside", "540", "14", "4", "0.78", "20", "true", "true", "true"),
		block("1", "Riverside", "570", "14", "5", "0.78", "20", "true", "true", "true"),
		block("1", "Riverside", "600", "9", "3", "0.78", "20", "true", "false", "false"),
		block("2", "Lakeshore", "540", "4", "3", "", "0", "true", "true", "false"),
		patient("1", "Riverside", "540", "Ann Lee", "5035550101", "540", "Dr Hart"),
		patient("1", "Riverside", "570", "Bo Wu", "5035550102", "585", "Dr Iyer"),
	), p)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != "ok" || rep.Flagged != 1 || len(rep.Practices) != 2 || rep.Day != "2026-12-08" || rep.ElapsedMs != 12 {
		t.Fatalf("report = %+v", rep)
	}
	a := rep.Practices[0].Alert
	if a == nil || !rep.Practices[0].Flagged || rep.Practices[1].Alert != nil || rep.Practices[1].Flagged {
		t.Fatalf("alerts: %+v / %+v", a, rep.Practices[1].Alert)
	}
	if a.Appointments != 28 || a.Confirmed != 9 || a.Unconfirmed != 19 || a.Excess != 13 || len(a.Blocks) != 2 {
		t.Errorf("alert = %+v", a)
	}
	if a.Message != "Confirmation rate 32% vs 78% normal; 19 patients at risk for the 9:00 and 9:30 blocks" {
		t.Errorf("message = %q", a.Message)
	}
	if len(a.Patients) != 2 || a.Patients[0].Name != "Ann Lee" || !a.Patients[1].ScheduledAt.Equal(day.Add(9*time.Hour+45*time.Minute)) {
		t.Errorf("patients = %+v", a.Patients)
	}
	// The practice's own rate is over the watched blocks: 15 of 35, against 0.8 on 7 and 0.78 on 28.
	if r := rep.Practices[0].Rate; r == nil || *r < 0.42 || *r > 0.44 {
		t.Errorf("practice rate = %v", r)
	}
	if rep.Practices[0].Baseline == nil || *rep.Practices[0].Baseline < 0.78 || *rep.Practices[0].Baseline > 0.79 {
		t.Errorf("practice baseline = %v", rep.Practices[0].Baseline)
	}
	// A baseline of too few days is not one, and a block with none is never flagged.
	if b := rep.Practices[1].Blocks[0]; b.Baseline != nil || b.Flagged {
		t.Errorf("thin block = %+v", b)
	}
	if rep.Practices[1].Rate == nil || *rep.Practices[1].Rate != 0.75 || rep.Practices[1].Baseline != nil {
		t.Errorf("practice 2: rate %v baseline %v", rep.Practices[1].Rate, rep.Practices[1].Baseline)
	}
	if !strings.Contains(rep.SQL, "{appointments}") {
		t.Error("the report does not carry the SQL with its placeholders")
	}
}

func TestParseNoRowsIsWaiting(t *testing.T) {
	rep, err := Parse(query.Result{}, Params{Day: day, AsOf: day})
	if err != nil || rep.Status != "waiting" || rep.Message == "" || rep.Practices == nil {
		t.Fatalf("rep = %+v, err = %v", rep, err)
	}
}

func TestParseRefusesWhatTheQueryDoesNotReturn(t *testing.T) {
	p := Params{Day: day, AsOf: day}
	for name, res := range map[string]query.Result{
		"missing column": {Columns: []string{"kind"}, Rows: [][]*string{{s("block")}}, TotalRows: 1},
		"cut off":        {Columns: cols, Rows: nil, TotalRows: 5000},
		"bad kind":       result([]*string{s("what"), s("1"), s("x"), s("540"), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil}),
		"bad number":     result(block("1", "x", "540", "many", "1", "", "0", "true", "true", "false")),
		"empty block":    result(block("1", "x", "540", "0", "0", "", "0", "true", "true", "false")),
	} {
		if _, err := Parse(res, p); !errors.Is(err, ErrUnexpected) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestPatientListIsCapped(t *testing.T) {
	rows := [][]*string{block("1", "R", "540", "300", "10", "0.8", "20", "true", "true", "true")}
	for range MaxPatients + 5 {
		rows = append(rows, patient("1", "R", "540", "A B", "5035550100", "540", "Dr H"))
	}
	rep, err := Parse(result(rows...), Params{Day: day, AsOf: day})
	if err != nil {
		t.Fatal(err)
	}
	a := rep.Practices[0].Alert
	if len(a.Patients) != MaxPatients || !a.Truncated || a.Unconfirmed != 290 {
		t.Errorf("%d patients listed, truncated=%v, unconfirmed %d", len(a.Patients), a.Truncated, a.Unconfirmed)
	}
}

func TestJoinBlocks(t *testing.T) {
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	for want, in := range map[string][]time.Time{
		"9:00":                 {at(9, 0)},
		"9:00 and 9:30":        {at(9, 0), at(9, 30)},
		"9:00, 9:30 and 10:00": {at(9, 0), at(9, 30), at(10, 0)},
	} {
		if got := joinBlocks(in); got != want {
			t.Errorf("joinBlocks = %q, want %q", got, want)
		}
	}
}
