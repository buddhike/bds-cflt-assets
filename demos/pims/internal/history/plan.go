package history

import (
	"math"
	"math/rand/v2"
	"slices"
	"time"

	"pims/internal/sim"
)

// propMax caps how much more often than average one patient comes.
const propMax = 6.0

// person is a patient as the plan knows them: when they register and leave, and how often
// they come. Names and contact details are made when their month is written.
type person struct {
	id       int64
	practice int // index into the roster
	reg      int // day index of registration; 0 also for those registered before the history
	churn    int // the last day they come; math.MaxInt for those who stay
	prop     float64
	dob      time.Time
	sex      string
	fresh    bool // registered during the history: the first appointment is a new-patient one
	seen     bool
	stamp    int // day+1 of the last day they had an appointment or visit
	pos      int // index in the practice's active list, -1 when not there
}

// provider is a clinician with a schedule.
type provider struct {
	name, department string
	join             int      // first day index at work
	off              int      // weekday that is a day off, or -1
	leave            [][2]int // day index ranges (inclusive) away
	id               uint64   // for the sick-day hash
}

// BadDay is a day that went wrong, so the history has real outliers.
type BadDay struct {
	Date time.Time
	// Kind is "storm" (every practice) or "reminder outage" (one practice).
	Kind string
	// PracticeID is zero for every practice.
	PracticeID int64
}

const (
	kindStorm  = "storm"
	kindOutage = "reminder outage"
)

// plan is everything fixed before the first day: the people, the providers and the bad days.
type plan struct {
	cfg       Config
	first     time.Time // first day of the history
	days      int
	cal       *calendar
	practices []sim.Practice
	provs     [][]provider
	people    []person
	churns    []int // people indexes ordered by the day after their last
	bad       []BadDay
	factor    []float64 // each practice's busyness
	offset    []float64 // each practice's confirmation rate relative to the group's
}

func newPlan(cfg Config) *plan {
	last := cfg.SimStart.AddDate(0, 0, -1)
	first := last.AddDate(-cfg.Years, 0, 1)
	p := &plan{cfg: cfg, first: first, days: int(last.Sub(first).Hours()/24) + 1, cal: newCalendar(), practices: sim.Practices()}
	rng := rand.New(rand.NewPCG(cfg.Seed, 0x9e3779b97f4a7c15))
	p.planProviders(rng)
	p.planPeople(rng)
	p.planBadDays(rng)
	return p
}

func (p *plan) date(day int) time.Time { return p.first.AddDate(0, 0, day) }

func (p *plan) planProviders(rng *rand.Rand) {
	byPractice := map[int64][]sim.Provider{}
	for _, pr := range sim.Providers() {
		byPractice[pr.PracticeID] = append(byPractice[pr.PracticeID], pr)
	}
	p.provs = make([][]provider, len(p.practices))
	p.factor = make([]float64, len(p.practices))
	p.offset = make([]float64, len(p.practices))
	var global uint64
	for i, pr := range p.practices {
		list := byPractice[pr.ID]
		keep := (len(list)*3 + 4) / 5 // 60% of the roster is there from the start
		for k, sp := range list {
			global++
			pv := provider{name: sp.Name, department: sp.Department, off: -1, id: global}
			if pr.ID != DemoPracticeID {
				if k >= keep { // the rest join over the years, which is the practice's growth
					pv.join = p.days/10 + (k-keep)*(p.days*8/10)/max(len(list)-keep, 1)
				}
				if k%4 == 3 {
					pv.off = 1 + (k/4)%5 // a four-day week
				}
			}
			// Two or three weeks away in a year, in spells of one to two weeks.
			for y := 0; y*365 < p.days; y++ {
				for range 2 {
					start := y*365 + rng.IntN(365)
					pv.leave = append(pv.leave, [2]int{start, start + 7 + rng.IntN(8)})
				}
			}
			p.provs[i] = append(p.provs[i], pv)
		}
		switch {
		case pr.ID == DemoPracticeID:
			p.factor[i] = 1.8 // a full house on Tuesday mornings
		default:
			p.factor[i] = 0.8 + 0.3*unit(mix64(cfg2(p.cfg.Seed, uint64(pr.ID), 11)))
			p.offset[i] = (unit(mix64(cfg2(p.cfg.Seed, uint64(pr.ID), 12))) - 0.5) * 0.09
		}
	}
}

func cfg2(seed, a, b uint64) uint64 { return seed ^ a*0x9e3779b97f4a7c15 ^ b*0xbf58476d1ce4e5b9 }

// unit maps a hash to [0, 1).
func unit(h uint64) float64 { return float64(h>>11) / (1 << 53) }

func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

// planPeople decides who registers where and when, how long they stay and how often they come.
func (p *plan) planPeople(rng *rand.Rand) {
	cfg := p.cfg
	weights := make([]float64, len(p.practices))
	var wsum float64
	for i := range p.practices {
		weights[i] = float64(len(p.provs[i]))
		wsum += weights[i]
	}
	pickPractice := func() int {
		r := rng.Float64() * wsum
		for i, w := range weights {
			if r < w {
				return i
			}
			r -= w
		}
		return len(weights) - 1
	}
	// Registrations ramp up over the years, on open days only.
	cum := make([]float64, p.days)
	var total float64
	for d := range p.days {
		if p.cal.open(p.date(d)) {
			total += 1 + 1.5*float64(d)/float64(p.days)
		}
		cum[d] = total
	}
	newPeople := cfg.TotalPatients - cfg.InitialPatients
	hazard := 1 - math.Pow(1-MonthlyChurn, 12.0/365)
	p.people = make([]person, 0, cfg.TotalPatients)
	day := 0
	for n := range cfg.TotalPatients {
		pe := person{id: PatientIDBase + int64(n) + 1, practice: pickPractice(), churn: math.MaxInt, pos: -1}
		regDate := p.first
		if n >= cfg.InitialPatients {
			// Stratified, so the days come out in order: the n-th new patient registers when the
			// cumulative ramp reaches its quantile.
			q := (float64(n-cfg.InitialPatients) + 0.5) / float64(newPeople) * total
			for day < p.days-1 && cum[day] < q {
				day++
			}
			pe.reg, pe.fresh = day, true
			regDate = p.date(day)
		}
		age, mean := 0, 0.0
		switch r := rng.Float64(); {
		case r < 0.19:
			age, mean = rng.IntN(18), 0.7
		case r < 0.52:
			age, mean = 18+rng.IntN(22), 0.6
		case r < 0.83:
			age, mean = 40+rng.IntN(25), 1.1
		default:
			age, mean = 65+rng.IntN(31), 2.0
		}
		const sigma = 0.7
		pe.prop = min(mean*math.Exp(sigma*rng.NormFloat64()-sigma*sigma/2), propMax)
		d := regDate.AddDate(-age, 0, -rng.IntN(365))
		pe.dob = time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
		switch r := rng.Float64(); {
		case r < 0.51:
			pe.sex = "F"
		case r < 0.99:
			pe.sex = "M"
		default:
			pe.sex = "X"
		}
		if t := math.Log(1-rng.Float64()) / math.Log(1-hazard); pe.reg+int(t) < p.days {
			pe.churn = pe.reg + int(t)
		}
		p.people = append(p.people, pe)
	}
	for i, pe := range p.people {
		if pe.churn != math.MaxInt {
			p.churns = append(p.churns, i)
		}
	}
	slices.SortStableFunc(p.churns, func(a, b int) int { return p.people[a].churn - p.people[b].churn })
}

// planBadDays puts a handful of bad days into the history: two storms that close the whole
// group down, and three outages of a practice's reminder service, one on a Tuesday of the demo
// practice's. They are a robust median's outliers.
func (p *plan) planBadDays(rng *rand.Rand) {
	find := func(frac float64, practice int64, kind string, wd time.Weekday) {
		d := int(frac*float64(p.days)) + rng.IntN(20)
		for ; d < p.days; d++ {
			date := p.date(d)
			if p.cal.open(date) && (wd < 0 || date.Weekday() == wd) {
				p.bad = append(p.bad, BadDay{Date: date, Kind: kind, PracticeID: practice})
				return
			}
		}
	}
	find(0.18, 3, kindOutage, -1)
	find(0.30, 0, kindStorm, -1)
	find(0.55, DemoPracticeID, kindOutage, time.Tuesday)
	find(0.72, 0, kindStorm, -1)
	find(0.85, 5, kindOutage, -1)
}

// badOn returns what went wrong on a date.
func (p *plan) badOn(date time.Time) []BadDay {
	var out []BadDay
	for _, b := range p.bad {
		if b.Date.Equal(date) {
			out = append(out, b)
		}
	}
	return out
}
