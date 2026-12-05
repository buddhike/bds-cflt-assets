package history

import (
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/brianvoe/gofakeit/v7"

	"pims/internal/sim"
)

// span is a calendar month of the history, as day indexes.
type span struct {
	label      string
	start, end int // inclusive
}

// Generator produces the history one month at a time, in order. It is used once: to produce it
// again, make another from the same Config.
type Generator struct {
	*plan
	months []span
	next   int

	rng     *rand.Rand
	active  [][]int32 // per practice: people who can come today
	queue   [][]int32 // per practice: people registered lately who have not been yet
	qhead   []int
	regCur  int
	churnAt int
	patN    int64
	apptN   int64
	visitN  int64
	reasons map[string][]string
	pending []appt
}

// appt is an appointment on its way to an outcome.
type appt struct {
	Appointment
	person int
	block  int // the half hour of the day, from 0 at 08:00
	remind bool
	// yes is whether the patient will confirm. timing is when: 0 for chance, timeEarly for before the
	// day and timeBatch for after the same-day batch, which the demo practice's quota fixes.
	yes    bool
	timing int8
}

const (
	timeEarly int8 = iota + 1
	timeBatch
)

// New returns a Generator for cfg.
func New(cfg Config) (*Generator, error) {
	cfg = cfg.withDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	pl := newPlan(cfg)
	g := &Generator{
		plan:    pl,
		rng:     rand.New(rand.NewPCG(cfg.Seed, 0x51ed270b3a9c1f07)),
		active:  make([][]int32, len(pl.practices)),
		queue:   make([][]int32, len(pl.practices)),
		qhead:   make([]int, len(pl.practices)),
		reasons: map[string][]string{},
	}
	for _, pr := range sim.Providers() {
		if _, ok := g.reasons[pr.Department]; !ok {
			g.reasons[pr.Department] = sim.ReasonsFor(pr.Department)
		}
	}
	start := 0
	for d := 1; d <= pl.days; d++ {
		if d == pl.days || pl.date(d).Day() == 1 {
			g.months = append(g.months, span{label: pl.date(start).Format("2006-01"), start: start, end: d - 1})
			start = d
		}
	}
	return g, nil
}

// Months is how many calendar months the history spans, the first and the last perhaps part of one.
func (g *Generator) Months() int { return len(g.months) }

// First and Last are the first and last day of the history.
func (g *Generator) First() time.Time { return g.first }
func (g *Generator) Last() time.Time  { return g.date(g.days - 1) }

// BadDays are the days that went wrong.
func (g *Generator) BadDays() []BadDay { return append([]BadDay(nil), g.bad...) }

// Next returns the next month, or false after the last. Without text the names and contact
// details are left empty: the counts and every other value are the same, and it costs much less,
// which is what counting and skipping a month that is already written want.
func (g *Generator) Next(text bool) (Month, bool) {
	if g.next >= len(g.months) {
		return Month{}, false
	}
	sp := g.months[g.next]
	g.next++
	m := Month{Label: sp.label}
	for d := sp.start; d <= sp.end; d++ {
		g.day(d, &m)
	}
	if text {
		g.fillText(&m, sp)
	}
	return m, true
}

func (g *Generator) chance(p float64) bool { return g.rng.Float64() < p }

// day produces one day: registrations, those who leave, and then, if the practices are open,
// their appointments, walk-ins and visits.
func (g *Generator) day(d int, m *Month) {
	for g.regCur < len(g.people) && g.people[g.regCur].reg <= d {
		i := g.regCur
		g.regCur++
		pe := &g.people[i]
		pe.pos = len(g.active[pe.practice])
		g.active[pe.practice] = append(g.active[pe.practice], int32(i))
		if pe.fresh {
			g.queue[pe.practice] = append(g.queue[pe.practice], int32(i))
		}
		g.patN++
		m.Patients = append(m.Patients, Patient{
			ID: pe.id, PracticeID: g.practices[pe.practice].ID, MRN: fmt.Sprintf("M%09d", MRNBase+g.patN),
			DateOfBirth: pe.dob, Sex: pe.sex,
		})
	}
	for g.churnAt < len(g.churns) && g.people[g.churns[g.churnAt]].churn < d {
		g.leave(g.churns[g.churnAt])
		g.churnAt++
	}
	date := g.date(d)
	if !g.cal.open(date) {
		return
	}
	bad := g.badOn(date)
	for pi := range g.practices {
		g.practiceDay(d, date, pi, bad, m)
	}
}

// leave takes a person off their practice's active list.
func (g *Generator) leave(i int) {
	pe := &g.people[i]
	if pe.pos < 0 {
		return
	}
	list := g.active[pe.practice]
	last := list[len(list)-1]
	list[pe.pos] = last
	g.people[last].pos = pe.pos
	g.active[pe.practice] = list[:len(list)-1]
	pe.pos = -1
}

// works reports whether provider pv is at work on day d.
func (g *Generator) works(pv *provider, d int, wd time.Weekday) bool {
	if d < pv.join || int(wd) == pv.off {
		return false
	}
	for _, l := range pv.leave {
		if d >= l[0] && d <= l[1] {
			return false
		}
	}
	return unit(mix64(cfg2(g.cfg.Seed, pv.id, uint64(d)))) >= 0.015 // a sick day
}

var deptDemand = map[string]float64{
	"General Practice": 1.0, "Paediatrics": 0.95, "Cardiology": 0.8, "Dermatology": 0.8, "Orthopaedics": 0.85, "Immunisation": 0.85,
}

func (g *Generator) practiceDay(d int, date time.Time, pi int, bad []BadDay, m *Month) {
	pr := g.practices[pi]
	storm, outage := false, false
	for _, b := range bad {
		switch {
		case b.Kind == kindStorm:
			storm = true
		case b.PracticeID == pr.ID:
			outage = true
		}
	}
	wd := date.Weekday()
	base := BaseFill * seasonFactor(date) * (1 + TrendPerYear*float64(d)/365) * g.factor[pi]
	if storm {
		base *= 0.55
	}
	win := winter(date.Month())
	demoTue := pr.ID == DemoPracticeID && wd == time.Tuesday

	g.pending = g.pending[:0]
	for j := range g.provs[pi] {
		pv := &g.provs[pi][j]
		if !g.works(pv, d, wd) {
			continue
		}
		var busy [slotsPerDay]bool
		for s := range slotsPerDay {
			if busy[s] {
				continue
			}
			hour := openHour + s/slotsPerHour
			demand := base * slotDemand(wd, hour) * deptDemand[pv.department]
			if demoTue && hour == 9 {
				demand *= 1.3 // the demo practice is full on Tuesday at nine
			}
			if g.rng.Float64() >= min(MaxFill, demand) {
				continue
			}
			pe := g.pickPatient(pi, d)
			if pe < 0 {
				continue
			}
			demoBlock := demoTue && hour == 9
			typ := g.typeFor(pe, pv.department, win, demoBlock)
			dur := g.durationFor(pv.department, typ)
			if demoBlock {
				dur = slotMinutes // short appointments, so more fit in the half hour the quota counts
			}
			if dur == 30 && (s+1 >= slotsPerDay || busy[s+1]) {
				dur = 15
			}
			for k := range dur / slotMinutes {
				busy[s+k] = true
			}
			g.apptN++
			at := date.Add(time.Duration(hour)*time.Hour + time.Duration(s%slotsPerHour*slotMinutes)*time.Minute)
			g.pending = append(g.pending, appt{
				Appointment: Appointment{
					ID: AppointmentIDBase + g.apptN, PatientID: g.people[pe].id, PracticeID: pr.ID,
					Provider: pv.name, Department: pv.department, ScheduledAt: at, DurationMinutes: dur,
					Reason: g.pickReason(pv.department), Type: typ,
				},
				person: pe, block: s / 2,
			})
		}
	}
	g.settle(pi, date, storm, outage, win, m)
	g.walkIns(d, date, pi, storm, win, m)
}

// pickPatient chooses who takes an appointment: a patient registered lately who has not been in
// yet, or otherwise anyone at the practice, the more often the more they usually come. Nobody
// has two appointments or visits on a day. It returns -1 when it finds nobody.
func (g *Generator) pickPatient(pi, d int) int {
	if q := g.queue[pi]; g.qhead[pi] < len(q) && g.chance(0.55) {
		for g.qhead[pi] < len(q) {
			i := int(q[g.qhead[pi]])
			pe := &g.people[i]
			if pe.seen || pe.pos < 0 || d-pe.reg > 28 {
				g.qhead[pi]++ // gone, or been already, or waited too long to count as new
				continue
			}
			if pe.stamp != d+1 {
				g.qhead[pi]++
				pe.stamp = d + 1
				return i
			}
			break
		}
	}
	list := g.active[pi]
	if len(list) == 0 {
		return -1
	}
	for range 30 {
		i := int(list[g.rng.IntN(len(list))])
		pe := &g.people[i]
		if pe.stamp == d+1 || g.rng.Float64()*propMax > pe.prop {
			continue
		}
		pe.stamp = d + 1
		return i
	}
	return -1
}

func (g *Generator) pickReason(department string) string {
	r := g.reasons[department]
	if len(r) == 0 {
		return ""
	}
	return r[g.rng.IntN(len(r))]
}

// typeFor draws why a patient comes. A patient's first appointment is a new-patient one, and
// the demo practice keeps its Tuesday mornings for booked care: no urgent ones.
func (g *Generator) typeFor(i int, dept string, win float64, demoBlock bool) string {
	pe := &g.people[i]
	if pe.fresh && !pe.seen {
		pe.seen = true
		if g.chance(0.92) {
			return sim.TypeNewPatient
		}
	}
	pe.seen = true
	var urgent, tele, annual float64
	switch dept {
	case "General Practice":
		urgent, tele, annual = 0.05+0.06*win, 0.14, 0.2
	case "Paediatrics":
		urgent, tele, annual = 0.05+0.06*win, 0.06, 0.25
	case "Cardiology":
		urgent, tele, annual = 0.02, 0.12, 0.1
	case "Dermatology":
		urgent, tele, annual = 0.01, 0.18, 0.05
	case "Orthopaedics":
		urgent, annual = 0.08, 0.08
	case "Immunisation":
		annual = 0.6
	}
	if demoBlock {
		urgent = 0
	}
	switch r := g.rng.Float64(); {
	case r < urgent:
		return sim.TypeUrgent
	case r < urgent+tele:
		return sim.TypeTelehealth
	case r < urgent+tele+annual:
		return sim.TypeAnnual
	}
	return sim.TypeFollowUp
}

// durationFor is how long a booked appointment is, in minutes.
func (g *Generator) durationFor(dept, typ string) int {
	switch {
	case typ == sim.TypeNewPatient, dept == "Cardiology", dept == "Orthopaedics":
		return 30
	case dept == "Immunisation", typ == sim.TypeTelehealth:
		return 15
	case typ == sim.TypeAnnual && g.chance(0.5), g.chance(0.2):
		return 30
	}
	return 15
}

// settle decides how each of the day's appointments at a practice ended: cancelled by the
// patient, confirmed or not, missed, or kept, and writes a visit for each one kept.
func (g *Generator) settle(pi int, date time.Time, storm, outage bool, win float64, m *Month) {
	pr := g.practices[pi]
	wd := date.Weekday()
	// The quota of the demo practice's Tuesday mornings does not hold in a storm. On the day of its
	// reminder outage it does, but only the answers before the day are written (see answer): the
	// block ends at DemoPreDayRate, which is what the page that looks for an abnormal day should find.
	quota := pr.ID == DemoPracticeID && wd == time.Tuesday && !storm
	dayRate := ConfirmRate + g.offset[pi] + g.rng.NormFloat64()*0.02
	var blocks [2][]int // the appointments of each of the quota's half hours that are not cancelled
	for k := range g.pending {
		a := &g.pending[k]
		hour := a.ScheduledAt.Hour()
		late := float64(hour - openHour)
		isNew := a.Type == sim.TypeNewPatient
		cancel := 0.035 + 0.006*late
		if isNew {
			cancel *= 1.5
		}
		if storm {
			cancel = min(cancel*5, 0.6)
		}
		inQuota := quota && hour == 9
		a.remind = a.Type != sim.TypeUrgent && (inQuota || !g.chance(0.04))
		if a.remind {
			day := midnight(a.ScheduledAt).Add(-ReminderLead)
			a.ReminderSentAt = day.Add(ReminderHour*time.Hour + time.Duration(g.rng.IntN(15))*time.Minute)
		}
		a.Confirmation = sim.ConfirmationPending
		if g.chance(cancel) {
			a.Status, a.Confirmation = sim.StatusCancelled, sim.ConfirmationCancelledByPatient
			continue
		}
		if inQuota {
			blocks[a.block-(9-openHour)*2] = append(blocks[a.block-(9-openHour)*2], k)
			continue
		}
		p := dayRate
		if isNew {
			p -= 0.12
		}
		if a.Type == sim.TypeTelehealth {
			p += 0.04
		}
		if hour >= 15 {
			p -= 0.03
		}
		if storm {
			p *= 0.6
		}
		if a.remind && g.chance(min(max(p, 0.05), 0.97)) {
			a.yes = true
		}
	}
	for _, idx := range blocks {
		// The nearest whole number to DemoConfirmRate of the block, whoever they are, so a block is
		// never more than half an appointment off 78%, and of the block DemoPreDayRate answer the
		// reminder of two days before: the rest of those who confirm wait for the same-day batch.
		n := min(max(int(math.Round(DemoConfirmRate*float64(len(idx)))), 0), len(idx))
		early := min(int(math.Round(sim.DemoPreDayRate*float64(len(idx)))), n)
		g.rng.Shuffle(len(idx), func(x, y int) { idx[x], idx[y] = idx[y], idx[x] })
		for i, k := range idx[:n] {
			a := &g.pending[k]
			a.yes, a.timing = true, timeBatch
			if i < early {
				a.timing = timeEarly
			}
		}
	}
	for k := range g.pending {
		a := &g.pending[k]
		if a.remind && a.Status != sim.StatusCancelled {
			g.answer(a, pi, outage)
		}
		if a.Status != sim.StatusCancelled {
			g.outcome(a, storm, win, m)
		}
		m.Appointments = append(m.Appointments, a.Appointment)
	}
}

// answer gives a reminded appointment its reminders and, if the patient will confirm, the time
// they do. The reminder of two days before is already on it. A patient either answers that, before
// the day, or waits for the batch of same-day reminders that goes out at the practice's batch time and
// answers it within minutes (sim.shape). Only an appointment that starts SameDayLead after the batch
// is in it; the others can only be answered before the day. Those in the batch who did not answer
// before are reminded again, and the reminder's time is then the batch's, the latest one sent. On a
// day the practice's reminder service was out the batch never goes: nobody is reminded again and
// nobody answers after the day begins, which is the dip the page looks for.
func (g *Generator) answer(a *appt, pi int, outage bool) {
	pr := g.practices[pi]
	inBatch := sim.InSameDayBatch(pr.ID, a.ScheduledAt)
	early := !inBatch || a.timing == timeEarly
	if a.timing == 0 && inBatch && a.yes {
		early = g.chance(sim.PreDayShare(pr.ID, a.ScheduledAt.Hour()))
	}
	if early {
		if a.yes {
			g.confirmEarly(a)
		}
		return
	}
	if outage {
		return // the batch did not go
	}
	day := midnight(a.ScheduledAt)
	a.ReminderSentAt = day.Add(sim.SameDayBatch(pr.ID) + time.Duration(g.rng.Int64N(int64(sim.BatchJitter))))
	if !a.yes {
		return
	}
	var delay time.Duration
	if g.chance(1 - sim.AnswerTailShare) {
		delay = sim.AnswerMin + time.Duration(g.rng.Int64N(int64(sim.AnswerSpan)))
	} else {
		delay = sim.AnswerTailMin + time.Duration(g.rng.Int64N(int64(sim.AnswerTailSpan)))
	}
	a.Confirmation = sim.ConfirmationConfirmed
	a.ConfirmedAt = a.ReminderSentAt.Add(delay)
}

// confirmEarly marks the appointment confirmed in answer to the reminder of two days before: most
// within hours, the rest by the evening before the day, so none is after midnight.
func (g *Generator) confirmEarly(a *appt) {
	var delay time.Duration
	if g.chance(0.6) {
		delay = time.Duration(5+g.rng.IntN(235)) * time.Minute
	} else {
		delay = 4*time.Hour + time.Duration(g.rng.IntN(30*60))*time.Minute
	}
	a.Confirmation = sim.ConfirmationConfirmed
	a.ConfirmedAt = a.ReminderSentAt.Add(delay)
}

// outcome decides whether a patient who did not cancel came, and writes the visit if they did.
// Confirmed patients rarely miss an appointment, unconfirmed ones often do, and late
// appointments and new patients are missed more than early ones and regular patients.
func (g *Generator) outcome(a *appt, storm bool, win float64, m *Month) {
	hour := a.ScheduledAt.Hour()
	p := 0.035 + 0.008*float64(hour-openHour)
	if a.Type == sim.TypeNewPatient {
		p *= 1.7
	}
	if a.Type == sim.TypeTelehealth {
		p *= 1.3
	}
	if a.Confirmation == sim.ConfirmationConfirmed {
		p *= 0.35
	} else {
		p *= 2.4
	}
	if storm {
		p = min(p*3, 0.5)
	}
	if g.chance(p) {
		a.Status = sim.StatusNoShow
		return
	}
	a.Status = sim.StatusCompleted
	checkIn := a.ScheduledAt.Add(time.Duration(g.rng.IntN(10)) * time.Minute)
	var mins int
	switch {
	case a.Type == sim.TypeTelehealth:
		mins = 10 + g.rng.IntN(11)
	case a.DurationMinutes >= 30:
		mins = 20 + g.rng.IntN(23)
	default:
		mins = 8 + g.rng.IntN(17)
	}
	g.visitN++
	m.Visits = append(m.Visits, Visit{
		ID: VisitIDBase + g.visitN, PatientID: a.PatientID, PracticeID: a.PracticeID, AppointmentID: a.ID,
		Type: sim.VisitScheduled, Provider: a.Provider, Department: a.Department, Reason: a.Reason,
		CheckIn: checkIn, CheckOut: checkIn.Add(time.Duration(mins) * time.Minute),
		Diagnosis: g.diagnosis(a.Department, win),
	})
}

// walkIns adds the day's patients who came without an appointment, and those brought in as
// emergencies. There are more in winter.
func (g *Generator) walkIns(d int, date time.Time, pi int, storm bool, win float64, m *Month) {
	lambda := WalkInsPerDay * (1 + 0.8*win) * float64(len(g.provs[pi])) / 7.5
	if storm {
		lambda *= 0.5
	}
	n := 0
	for l, p := math.Exp(-lambda), g.rng.Float64(); p > l; p *= g.rng.Float64() { // Knuth's Poisson
		n++
	}
	var gps []int
	for j, pv := range g.provs[pi] {
		if pv.department == "General Practice" && pv.join <= d {
			gps = append(gps, j)
		}
	}
	for range n {
		pe := g.pickPatient(pi, d)
		if pe < 0 {
			return
		}
		var hourW float64
		r := g.rng.Float64() * hourSum
		hour := openHour
		for h, w := range hourCurve {
			hourW += w
			if r < hourW {
				hour = openHour + h
				break
			}
		}
		in := date.Add(time.Duration(hour)*time.Hour + time.Duration(g.rng.IntN(60))*time.Minute)
		v := Visit{PatientID: g.people[pe].id, PracticeID: g.practices[pi].ID, CheckIn: in}
		switch {
		case g.chance(EmergencyShare):
			desk := sim.EmergencyDesk()
			v.Type, v.Provider, v.Department = sim.VisitEmergency, desk.Name, desk.Department
			er := sim.EmergencyReasons()
			v.Reason = er[g.rng.IntN(len(er))]
			v.CheckOut = in.Add(time.Duration(30+g.rng.IntN(91)) * time.Minute)
		default:
			pv := g.provs[pi][0]
			if len(gps) > 0 {
				pv = g.provs[pi][gps[g.rng.IntN(len(gps))]]
			}
			v.Type, v.Provider, v.Department = sim.VisitWalkIn, pv.name, pv.department
			wr := sim.WalkInReasons()
			v.Reason = wr[g.rng.IntN(len(wr))]
			v.CheckOut = in.Add(time.Duration(15+g.rng.IntN(36)) * time.Minute)
		}
		v.Diagnosis = g.diagnosis(v.Department, win)
		g.visitN++
		v.ID = VisitIDBase + g.visitN
		m.Visits = append(m.Visits, v)
	}
}

type weighted struct {
	code        string
	weight      float64
	respiratory bool
}

var diagnoses = map[string][]weighted{
	"General Practice": {{"Z00.00", 3, false}, {"I10", 3, false}, {"E11.9", 2, false}, {"M54.5", 2, false}, {"R50.9", 1, false}, {"K21.9", 1.5, false},
		{"N39.0", 1, false}, {"J06.9", 2, true}, {"J20.9", 1, true}},
	"Paediatrics":  {{"Z00.129", 3, false}, {"H66.90", 2, false}, {"R50.9", 1.5, false}, {"J06.9", 2, true}, {"J45.909", 1.2, true}},
	"Cardiology":   {{"I10", 3, false}, {"I48.91", 1.5, false}, {"I25.10", 1.5, false}, {"R00.2", 1, false}, {"R07.9", 1, false}},
	"Dermatology":  {{"L30.9", 3, false}, {"L20.9", 2, false}, {"D22.9", 1.5, false}, {"L70.0", 1.5, false}},
	"Orthopaedics": {{"M25.561", 2, false}, {"S93.401A", 1.5, false}, {"M75.100", 1.5, false}, {"S52.501A", 1, false}, {"M54.5", 2, false}},
	"Immunisation": {{"Z23", 1, false}},
	"Emergency":    {{"R10.9", 2, false}, {"R06.02", 2, true}, {"S09.90XA", 1, false}, {"R50.9", 1.5, false}, {"R07.9", 1.5, false}},
}

// diagnosis draws an ICD-10 code for a department. Respiratory ones are more likely in winter.
func (g *Generator) diagnosis(dept string, win float64) string {
	list := diagnoses[dept]
	if len(list) == 0 {
		list = diagnoses["General Practice"]
	}
	var sum float64
	w := make([]float64, len(list))
	for i, e := range list {
		w[i] = e.weight
		if e.respiratory {
			w[i] *= 1 + 3*win
		}
		sum += w[i]
	}
	r := g.rng.Float64() * sum
	for i, e := range list {
		if r < w[i] {
			return e.code
		}
		r -= w[i]
	}
	return list[len(list)-1].code
}

// fillText gives the month's new patients names and contact details, made by a faker seeded
// from the month alone, so what is written does not depend on what was skipped before it.
func (g *Generator) fillText(m *Month, sp span) {
	fake := gofakeit.New(g.cfg.Seed ^ mix64(uint64(sp.start)+1))
	r := rand.New(rand.NewPCG(g.cfg.Seed, uint64(sp.start)+0x2545f4914f6cdd1d))
	domains := []string{"example.com", "example.org", "example.net"}
	for i := range m.Patients {
		p := &m.Patients[i]
		p.FirstName, p.LastName = fake.FirstName(), fake.LastName()
		addr := fake.Address()
		p.Address, p.City, p.State, p.Postcode = addr.Street, addr.City, addr.State, addr.Zip
		// 555-0100 to 555-0199 are the numbers reserved for fiction, as everywhere in the demo.
		p.Phone = fmt.Sprintf("%d555%04d", 200+r.IntN(800), 100+r.IntN(100))
		if r.Float64() >= 0.12 { // not everyone gives an email address
			p.Email = fmt.Sprintf("%s.%s%d@%s", letters(p.FirstName), letters(p.LastName), r.IntN(100), domains[r.IntN(len(domains))])
		}
	}
}

func letters(s string) string {
	out := make([]byte, 0, len(s))
	for _, c := range []byte(s) {
		switch {
		case c >= 'A' && c <= 'Z':
			out = append(out, c+'a'-'A')
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			out = append(out, c)
		}
	}
	return string(out)
}
