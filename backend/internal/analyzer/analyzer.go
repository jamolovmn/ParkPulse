// Package analyzer gateway loglaridagi hodisalarni mashina sessiyalariga yig'adi.
//
// V2 gateway'da bitta mashina logda shunday ko'rinadi:
//
//	--- 01H126WB ---  Mode: Check Out, visit: 0   <- 1-o'qish: mashina shlagbaum OLDIDA
//	Current permit found ... debt: 0               <- qarz (bo'lsa POS'ga to'lov so'raladi)
//	Relay exit 1: 1                                <- shlagbaum ochildi
//	--- 01H126WB ---  Mode: Check Out, visit: 0   <- kamera yana o'qidi -> yana "Relay" (TAKROR)
//	--- 01H126WB ---  Mode: Check Out, visit: 1   <- mashina o'tib bo'ldi
//	Exit visit created                             <- bazaga yozilgan HAQIQIY chiqish (bir marta)
//
// Shuning uchun:
//   - "Kirdi/Chiqdi" soni = "Entry/Exit visit created" (VISIT). Rele qatorlari emas —
//     kamera bitta mashinani 2-4 marta o'qiydi va har o'qishda rele buyrug'i keladi.
//   - Ochilish turi mashinaning BIRINCHI rele buyrug'ida aniqlanadi, keyingilari
//     "takroriy" deb sanaladi (DuplicateOpens), alohida ochilish emas.
//
// Ochilish turlari:
//
//	entry     — kirish.
//	exit      — chiqish, qarz yo'q (bepul vaqt yoki oldindan to'langan).
//	paid      — chiqish, POS'da to'lov so'raldi va keyin ochildi.
//	violation — chiqish, qarz bor edi, lekin to'lovsiz ochildi.
//	remote    — mashinasiz ochildi, lekin pult/operator signali bor (V1 loglari).
//	failsafe  — bulut bilan aloqa yo'q, gateway relelarni o'zi ochdi.
//	ghost     — mashinasiz va hech qanday sababsiz ochildi.
//
// V1 loglarida (MODE/VISIT qatorlari yo'q) yo'nalish rele qatoridagi darvozadan
// olinadi va trafik birinchi ochilishlar bo'yicha sanaladi.
package analyzer

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"parkpulse/backend/internal/parser"
)

const (
	defaultPresence = 60 * time.Second // oxirgi o'qishdan keyin mashina shuncha vaqt "shlagbaum oldida"
	defaultSession  = 15 * time.Minute // shuncha vaqt o'qilmagan sessiya yopiladi
	defaultSignal   = 5 * time.Second  // failsafe/pult signali ochilishdan shuncha oldin bo'lishi mumkin
	readLink        = 3 * time.Second  // ANPR va MODE qatori orasidagi eng katta farq
	trafficHours    = 24
)

// OpenKind — shlagbaum ochilishining turlari.
type OpenKind string

const (
	KindEntry     OpenKind = "entry"
	KindExit      OpenKind = "exit"
	KindPaid      OpenKind = "paid"
	KindViolation OpenKind = "violation"
	KindRemote    OpenKind = "remote"
	KindFailsafe  OpenKind = "failsafe"
	KindGhost     OpenKind = "ghost"
)

// Suspicious — shubhali ochilishlar: hisoblanadi va log konteksti bilan saqlanadi.
func (k OpenKind) Suspicious() bool {
	return k == KindViolation || k == KindGhost || k == KindFailsafe
}

func reasonOf(k OpenKind) string {
	switch k {
	case KindEntry:
		return ""
	case KindExit:
		return "Chiqish — qarz yo'q (bepul vaqt yoki oldindan to'langan)"
	case KindPaid:
		return "Terminalda to'lov so'raldi — keyin ochildi"
	case KindViolation:
		return "Qarzi bor edi (yoki terminal to'lovi o'tmadi) — to'lovsiz ochildi"
	case KindRemote:
		return "Mashinasiz — pult/operator bilan ochildi"
	case KindFailsafe:
		return "Bulut bilan aloqa yo'q — gateway relelarni o'zi ochdi (failsafe)"
	default:
		return "Mashinasiz va sababsiz ochildi"
	}
}

// Breakdown — ANPR'dan shlagbaum ochilguncha vaqtning bosqichlari.
type Breakdown struct {
	GatewayMs float64 `json:"gateway_ms"` // ANPR -> gateway so'rovni boshladi
	DbMs      float64 `json:"db_ms"`      // gateway -> bazadan permit
	PosMs     float64 `json:"pos_ms"`     // permit -> rele (to'lov bo'lsa uni kutish ham shu yerda)
}

// PassEvent — mashina uchun ANPR'dan birinchi ochilishgacha bo'lgan zanjir.
type PassEvent struct {
	Plate     string     `json:"plate"`
	Gate      string     `json:"gate"`
	AnprAt    time.Time  `json:"anpr_at"`
	RelayAt   time.Time  `json:"relay_at"`
	LatencyMs float64    `json:"latency_ms"`
	Breakdown *Breakdown `json:"breakdown,omitempty"`
	// AutoPay — ochilish to'lovni kutgan (haydovchi kartani tutgan vaqt ham kiradi).
	// Bunday o'tishlar o'rtacha reaksiya vaqtiga qo'shilmaydi.
	AutoPay bool `json:"auto_pay,omitempty"`
}

// OpenEvent — shlagbaumning bitta (birinchi) ochilishi, turi bilan.
type OpenEvent struct {
	Kind    OpenKind  `json:"kind"`
	Plate   string    `json:"plate,omitempty"`
	Gate    string    `json:"gate"`
	OpenAt  time.Time `json:"open_at"`
	Reason  string    `json:"reason"`
	Debt    int       `json:"debt,omitempty"`
	Amount  int       `json:"amount,omitempty"`
	Payment string    `json:"payment,omitempty"` // terminal natijasi: success | failed | unconfirmed
	Raw     string    `json:"raw,omitempty"`
	Context []string  `json:"context,omitempty"`
}

type Stats struct {
	TotalPasses    int            `json:"total_passes"` // mashinaga bog'langan birinchi ochilishlar
	AvgLatencyMs   float64        `json:"avg_latency_ms"`
	GhostCount     int            `json:"ghost_count"` // shubhali: violation + failsafe + ghost
	Opens          map[string]int `json:"opens"`       // OpenKind -> soni
	Entered        int            `json:"entered"`     // haqiqiy kirganlar (Entry visit created)
	Exited         int            `json:"exited"`      // haqiqiy chiqqanlar (Exit visit created)
	DuplicateOpens int            `json:"duplicate_opens"`
	// Terminal to'lovlari: requested (har mashina uchun bir marta) / success / failed / unconfirmed
	Payments map[string]int `json:"payments"`
}

// TrafficPoint — bir soatdagi kirish/chiqish soni.
type TrafficPoint struct {
	Hour  time.Time `json:"hour"`
	Enter int       `json:"enter"`
	Exit  int       `json:"exit"`
}

// Message — WebSocket'ga ketadigan yagona konvert.
type Message struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

// car — bitta mashinaning bitta darvozadagi o'tishi (kirish yoki chiqish).
type car struct {
	plate     string
	dir       string // "enter" | "exit"
	gate      string // "exit 1"
	anprAt    time.Time
	lastRead  time.Time // oxirgi o'qish (log vaqti)
	gatewayAt time.Time
	permitAt  time.Time
	debt      int
	posAt     time.Time
	amount    int
	payResult string    // oxirgi terminal natijasi
	openAt    time.Time // birinchi ochilish (zero = hali ochilmagan)
	done      bool      // VISIT keldi — mashina o'tib bo'ldi
	seen      time.Time // wall-clock, tozalash uchun
}

// cstate — bitta gateway konteynerining holati.
type cstate struct {
	lastPlate  string
	lastAnprAt time.Time
	active     *car // oxirgi MODE qatori tegishli mashina (DEBT/MAPPING/qadamlar shunga)
	cars       map[string]*car
	failsafeAt time.Time
	remoteAt   time.Time
	lastOrphan map[string]time.Time // darvoza -> oxirgi mashinasiz ochilish (seriyani bitta sanash uchun)
	hasVisits  bool                 // V2 (VISIT qatorlari bor) — trafik VISIT bo'yicha sanaladi
	hasModes   bool                 // V2 (MODE qatorlari bor). Yo'q bo'lsa V1: mashina ANPR + rele/POS'dan topiladi
}

type Analyzer struct {
	Out       chan Message
	ContextFn func(container string) []string

	presence time.Duration
	session  time.Duration
	signal   time.Duration

	st       map[string]*cstate
	stats    Stats
	sumMs    float64
	latencyN int
	traffic  map[int64]*TrafficPoint
}

func New() *Analyzer {
	return &Analyzer{
		Out:      make(chan Message, 256),
		presence: envDuration("PRESENCE_SEC", defaultPresence),
		session:  envDuration("SESSION_SEC", defaultSession),
		signal:   envDuration("SIGNAL_SEC", defaultSignal),
		st:       make(map[string]*cstate),
		traffic:  make(map[int64]*TrafficPoint),
		stats:    Stats{Opens: make(map[string]int), Payments: make(map[string]int)},
	}
}

func envDuration(key string, def time.Duration) time.Duration {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return time.Duration(v) * time.Second
	}
	return def
}

func (a *Analyzer) Run(ctx context.Context, in <-chan *parser.Event) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	slide := time.NewTicker(time.Hour)
	defer slide.Stop()

	a.emitTraffic()
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-in:
			a.handle(ev)
		case now := <-tick.C:
			a.expire(now)
		case <-slide.C:
			a.emitTraffic()
		}
	}
}

func (a *Analyzer) state(container string) *cstate {
	c := a.st[container]
	if c == nil {
		c = &cstate{cars: make(map[string]*car), lastOrphan: make(map[string]time.Time)}
		a.st[container] = c
	}
	return c
}

func dirOf(gate string) string {
	if strings.HasPrefix(gate, "enter") {
		return "enter"
	}
	return "exit"
}

func carKey(plate, dir string) string { return plate + "@" + dir }

func (a *Analyzer) handle(ev *parser.Event) {
	c := a.state(ev.Container)
	switch ev.Type {
	case parser.EventANPR:
		c.lastPlate, c.lastAnprAt = ev.Plate, ev.Timestamp

	case parser.EventMode:
		c.hasModes = true
		a.onRead(c, ev)

	case parser.EventMapping:
		if c.active != nil && !c.active.done {
			c.active.gate = ev.Gate
		}

	case parser.EventGateway:
		if s := c.active; s != nil && s.gatewayAt.IsZero() && s.openAt.IsZero() {
			s.gatewayAt = ev.Timestamp
		}

	case parser.EventPermit:
		if s := c.active; s != nil && s.permitAt.IsZero() && s.openAt.IsZero() {
			s.permitAt = ev.Timestamp
		}

	case parser.EventDebt:
		if c.active != nil && c.active.openAt.IsZero() {
			c.active.debt = ev.Debt
		}

	case parser.EventPOS:
		s := c.active
		if ev.Plate != "" {
			if x := c.cars[carKey(ev.Plate, "exit")]; x != nil && !x.done {
				s = x
			}
		}
		if s == nil && !c.hasModes {
			s = a.v1Car(c, ev.Plate, "exit", ev.Timestamp)
		}
		if s != nil && s.posAt.IsZero() {
			s.posAt = ev.Timestamp
			s.amount = ev.Amount
			a.stats.Payments["requested"]++
		}

	case parser.EventPayment:
		a.stats.Payments[ev.Result]++
		s := c.cars[carKey(ev.Plate, "exit")]
		if s == nil {
			s = c.active
		}
		if s != nil && !s.done {
			s.payResult = ev.Result
		}

	case parser.EventFailsafe:
		c.failsafeAt = ev.Timestamp

	case parser.EventRemote:
		c.remoteAt = ev.Timestamp

	case parser.EventOpen:
		a.onOpen(c, ev)

	case parser.EventVisit:
		a.onVisit(c, ev)
	}
}

// onRead — "Mode: Check In/Out, visit: N" qatori (undan oldingi ANPR qatori bilan).
func (a *Analyzer) onRead(c *cstate, ev *parser.Event) {
	if c.lastPlate == "" || ev.Timestamp.Sub(c.lastAnprAt) > readLink || ev.Timestamp.Before(c.lastAnprAt) {
		c.active = nil
		return
	}
	dir := dirOf(ev.Gate)
	key := carKey(c.lastPlate, dir)
	s := c.cars[key]
	if s == nil || s.done || c.lastAnprAt.Sub(s.lastRead) > a.session {
		// visit 1 ham yangi sessiya ochishi mumkin (birinchi o'qish o'tkazib yuborilgan bo'lsa)
		s = &car{plate: c.lastPlate, dir: dir, gate: dir + " 1", anprAt: c.lastAnprAt}
		c.cars[key] = s
	}
	s.lastRead = c.lastAnprAt
	s.seen = time.Now()
	c.active = s
}

// onOpen — rele ochish buyrug'i.
func (a *Analyzer) onOpen(c *cstate, ev *parser.Event) {
	dir := dirOf(ev.Gate)
	// Shu yo'nalishda presence oynasida o'qilgan, eng so'nggi mashina.
	var s *car
	for _, x := range c.cars {
		if x.dir != dir || x.done {
			continue
		}
		if d := ev.Timestamp.Sub(x.lastRead); d < 0 || d > a.presence {
			continue
		}
		if s == nil || x.lastRead.After(s.lastRead) {
			s = x
		}
	}

	if s == nil && !c.hasModes {
		s = a.v1Car(c, "", dir, ev.Timestamp)
	}
	if s == nil {
		// Mashinasiz ochilishlar seriyasi (masalan rele aloqasi yo'q — gateway har soniyada
		// qayta yuboradi yoki failsafe ikkala darvozani ochadi) bitta hodisa deb sanaladi.
		last, seen := c.lastOrphan[ev.Gate]
		c.lastOrphan[ev.Gate] = ev.Timestamp
		if seen && within(ev.Timestamp.Sub(last), 3*time.Second) {
			a.stats.DuplicateOpens++
			return
		}
		kind := KindGhost
		switch {
		case !c.failsafeAt.IsZero() && within(ev.Timestamp.Sub(c.failsafeAt), a.signal):
			kind = KindFailsafe
		case !c.remoteAt.IsZero() && within(ev.Timestamp.Sub(c.remoteAt), a.signal):
			kind = KindRemote
		}
		a.emitOpen(c, kind, ev, nil)
		return
	}

	if !s.openAt.IsZero() {
		a.stats.DuplicateOpens++ // shu mashina uchun takroriy buyruq (kamera qayta o'qidi)
		return
	}
	s.openAt = ev.Timestamp
	if ev.Gate != "" {
		s.gate = ev.Gate
	}

	kind := KindEntry
	if dir == "exit" {
		switch {
		case !s.posAt.IsZero() && s.payResult == "failed":
			kind = KindViolation // terminal "VRP failed" dedi, lekin shlagbaum ochildi
		case !s.posAt.IsZero():
			kind = KindPaid
		case s.debt > 0:
			kind = KindViolation
		default:
			kind = KindExit
		}
	}
	a.emitPass(s, ev)
	a.emitOpen(c, kind, ev, s)
}

// onVisit — "Entry/Exit visit created": mashina haqiqatan o'tdi.
func (a *Analyzer) onVisit(c *cstate, ev *parser.Event) {
	c.hasVisits = true
	dir := dirOf(ev.Gate)
	if s := c.active; s != nil && s.dir == dir {
		s.done = true
	} else if s := c.cars[carKey(c.lastPlate, dir)]; s != nil {
		s.done = true
	}
	if dir == "enter" {
		a.stats.Entered++
	} else {
		a.stats.Exited++
	}
	a.addTraffic(ev.Timestamp, dir)
	a.emitStats()
	a.emitTraffic()
}

// v1Car — V1 loglari uchun (MODE yo'q): oxirgi ANPR'dan mashina sessiyasini yasaydi.
// plate bo'sh bo'lsa oxirgi o'qilgan raqam olinadi (presence oynasida bo'lsa).
func (a *Analyzer) v1Car(c *cstate, plate, dir string, ts time.Time) *car {
	anprAt := ts
	if plate == "" || plate == c.lastPlate {
		if c.lastPlate == "" || !within(ts.Sub(c.lastAnprAt), a.presence) {
			if plate == "" {
				return nil
			}
		} else {
			plate, anprAt = c.lastPlate, c.lastAnprAt
		}
	}
	key := carKey(plate, dir)
	if s := c.cars[key]; s != nil && !s.done && within(ts.Sub(s.lastRead), a.presence) {
		return s
	}
	s := &car{plate: plate, dir: dir, gate: dir + " 1", anprAt: anprAt, lastRead: anprAt, seen: time.Now()}
	c.cars[key] = s
	return s
}

func within(d, max time.Duration) bool { return d >= 0 && d <= max }

func (a *Analyzer) expire(now time.Time) {
	for _, c := range a.st {
		for k, s := range c.cars {
			if now.Sub(s.seen) > a.session {
				if c.active == s {
					c.active = nil
				}
				delete(c.cars, k)
			}
		}
	}
	cutoff := now.Add(-trafficHours * time.Hour).Unix()
	for k := range a.traffic {
		if k < cutoff {
			delete(a.traffic, k)
		}
	}
}

func (a *Analyzer) emitPass(s *car, open *parser.Event) {
	total := durMs(open.Timestamp.Sub(s.anprAt))
	autoPay := !s.posAt.IsZero()
	var br *Breakdown
	if !s.permitAt.IsZero() {
		from := s.anprAt
		var gw float64
		if !s.gatewayAt.IsZero() {
			gw = durMs(s.gatewayAt.Sub(s.anprAt))
			from = s.gatewayAt
		}
		br = &Breakdown{GatewayMs: gw, DbMs: durMs(s.permitAt.Sub(from)), PosMs: durMs(open.Timestamp.Sub(s.permitAt))}
	}
	a.stats.TotalPasses++
	if !autoPay {
		a.sumMs += total
		a.latencyN++
		a.stats.AvgLatencyMs = a.sumMs / float64(a.latencyN)
	}
	a.Out <- Message{Type: "pass", Data: PassEvent{
		Plate: s.plate, Gate: s.gate, AnprAt: s.anprAt, RelayAt: open.Timestamp,
		LatencyMs: total, Breakdown: br, AutoPay: autoPay,
	}}
}

func (a *Analyzer) emitOpen(c *cstate, kind OpenKind, ev *parser.Event, s *car) {
	o := OpenEvent{Kind: kind, Gate: ev.Gate, OpenAt: ev.Timestamp, Reason: reasonOf(kind)}
	if s != nil {
		o.Plate, o.Debt, o.Amount, o.Payment = s.plate, s.debt, s.amount, s.payResult
		if o.Gate == "" {
			o.Gate = s.gate
		}
	}
	if kind.Suspicious() {
		a.stats.GhostCount++
		o.Raw = ev.Raw
		if a.ContextFn != nil {
			o.Context = a.ContextFn(ev.Container)
		}
	}
	a.stats.Opens[string(kind)]++
	// V1 (MODE/VISIT qatorlari yo'q): trafik mashinaga bog'langan birinchi ochilishlardan.
	// V2 da trafik faqat VISIT (Entry/Exit visit created) bo'yicha sanaladi.
	if !c.hasModes && s != nil {
		a.addTraffic(ev.Timestamp, s.dir)
	}
	a.Out <- Message{Type: "open", Data: o}
	a.emitStats()
	if !c.hasModes && s != nil {
		a.emitTraffic()
	}
}

func (a *Analyzer) addTraffic(ts time.Time, dir string) {
	h := ts.UTC().Truncate(time.Hour)
	p := a.traffic[h.Unix()]
	if p == nil {
		p = &TrafficPoint{Hour: h}
		a.traffic[h.Unix()] = p
	}
	if dir == "enter" {
		p.Enter++
	} else {
		p.Exit++
	}
}

// Traffic oxirgi 24 soatning soatlik qatorini qaytaradi (bo'sh soatlar 0 bilan).
func (a *Analyzer) Traffic() []TrafficPoint {
	end := time.Now().UTC().Truncate(time.Hour)
	out := make([]TrafficPoint, 0, trafficHours)
	for i := trafficHours - 1; i >= 0; i-- {
		h := end.Add(-time.Duration(i) * time.Hour)
		if p := a.traffic[h.Unix()]; p != nil {
			out = append(out, *p)
		} else {
			out = append(out, TrafficPoint{Hour: h})
		}
	}
	return out
}

func durMs(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func (a *Analyzer) emitStats() {
	s := a.stats
	s.Opens = copyMap(a.stats.Opens)
	s.Payments = copyMap(a.stats.Payments)
	a.Out <- Message{Type: "stats", Data: s}
}

func copyMap(m map[string]int) map[string]int {
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (a *Analyzer) emitTraffic() {
	a.Out <- Message{Type: "traffic", Data: a.Traffic()}
}
