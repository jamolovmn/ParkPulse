// Package parser log qatorlarini RegEx orqali tahlil qilib, Event'ga aylantiradi.
// RegEx'lar haqiqiy p24 log formatiga moslangan:
//
//	ANPR:   "20260703 12:59:02.065187 UTC 1 DEBUG [operator()] -------------- 01M635ZB -------------- - GatewayPlugin.cc:178"
//	POS:    "20260703 13:00:28.395886 UTC 1 DEBUG [makePayment] Vendotek exit 1: Requesting payment: 01M635ZB (20000) - POSWorker.cpp:67"
//	        "20260703 12:58:35.552016 UTC 1 DEBUG [handleCommand] Vendotek exit 1: The uid is already being processed: 01M635ZB - POSWorker.cpp:44"
//	OPEN:   "20260703 13:00:29.100000 UTC 1 DEBUG [openGate] Relay exit 1:  - RelayWorker.cpp:33"
//
// V2 gateway (parking24-gateway-ui:V2) qo'shimcha qatorlari:
//
//	MODE:     "Mode: Check Out, visit: 0 - GatewayPlugin.cc:220"   (visit 0 = shlagbaum oldida, 1 = o'tib bo'ldi)
//	VISIT:    "Exit visit created - GatewayPlugin.cc:413"          (bazaga yozilgan HAQIQIY o'tish — bir marta)
//	DEBT:     "Permit refreshed, debt: 5000 - GatewayPlugin.cc:418"
//	MAPPING:  "Mapping device: camera_exit_1 - GatewayPlugin.cc:607"
//	RELAY:    "Relay exit 1: 1 - RelayWorker.cpp:31"               (1 = ochish buyrug'i)
//	FAILSAFE: "Parking24 connection is not alive, opening relays"  (bulut yo'q — gateway o'zi ochadi)
//
// Muhim farq: POS = "to'lov so'raldi" (pul), OPEN = "shlagbaum jismonan ochildi"
// (temir). Ilgari ikkalasi bitta EventRelay edi va RelayWorker'ning HAR QANDAY
// qatori (jumladan "Connection is closed") ochilish deb hisoblanardi — arvoh
// ochilishlar shundan kelib chiqardi.
package parser

import (
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type EventType string

// Zanjir (real p24 loglaridan): ANPR (1) -> GATEWAY (2) -> PERMIT/DB (3) -> POS (4)
// OPEN va REMOTE zanjirdan tashqarida — shlagbaumning jismoniy holati.
const (
	EventANPR    EventType = "ANPR"    // 1-qadam: raqam o'qildi
	EventGateway EventType = "GATEWAY" // 2-qadam: gateway ishga tushdi
	EventPermit  EventType = "PERMIT"  // 3-qadam: DB javobi (permit topildi/yaratildi)
	EventPOS     EventType = "POS"     // 4-qadam: POS'ga to'lov so'rovi
	EventOpen    EventType = "OPEN"    // shlagbaum jismonan ochildi (RelayWorker)
	EventRemote  EventType = "REMOTE"  // qorovul pultni bosdi

	// V2 hodisalari
	EventMode     EventType = "MODE"     // "Mode: Check In/Out, visit: N" — yo'nalish + o'qish bosqichi
	EventVisit    EventType = "VISIT"    // "Entry/Exit visit created" — haqiqiy o'tish
	EventDebt     EventType = "DEBT"     // "debt: N" — permit qarzi
	EventMapping  EventType = "MAPPING"  // "Mapping device: camera_exit_1" — darvoza raqami
	EventFailsafe EventType = "FAILSAFE" // bulut bilan aloqa yo'q, relelar o'zi ochildi
	EventPayment  EventType = "PAYMENT"  // to'lov natijasi: success / failed / unconfirmed
)

type Event struct {
	Type      EventType `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Container string    `json:"container"`
	Plate     string    `json:"plate,omitempty"` // 01M635ZB
	Gate      string    `json:"gate,omitempty"`  // "exit 1", "enter 1"
	Raw       string    `json:"raw"`

	// V2 maydonlari (faqat tegishli hodisalarda to'ldiriladi)
	Visit  int    `json:"visit,omitempty"`  // MODE: 0 = shlagbaum oldida, 1 = o'tib bo'ldi
	Amount int    `json:"amount,omitempty"` // POS: so'ralgan summa
	Debt   int    `json:"debt,omitempty"`   // DEBT: permit qarzi
	Result string `json:"result,omitempty"` // PAYMENT: success | failed | unconfirmed
}

var (
	// ANPR: chiziqlar orasidagi davlat raqami: "-------- 01M635ZB --------"
	reANPR = regexp.MustCompile(`-{3,}\s*([A-Z0-9]{5,10})\s*-{3,}`)
	// 2-qadam (Gateway): "In flight mode started" (yangi so'rov) yoki
	// "Recent permit found and assigned" (kesh'dan) — ANPR'dan ~0.1-0.2ms keyin
	reGateway = regexp.MustCompile(`(?i)\bIn flight mode started\b|\bRecent permit found and assigned\b`)
	// 3-qadam (DB): permit topildi yoki yaratildi
	rePermit = regexp.MustCompile(`(?i)\bCurrent permit found and assigned\b|\bPermit(?: visit)? created\b`)
	// 4-qadam (POS): to'lov so'rovi. Darvoza endi bu yerda emas — ko'p tilli
	// gateOf() orqali olinadi. "Processing payment", "Idle state" — to'lov EMAS.
	rePOS = regexp.MustCompile(`(?i)\b(?:Vendotek|QR)\b[^\n]*?(?:Requesting payment|The uid is already being processed)(?::\s*[A-Z0-9]+\s*\((\d+)\))?`)

	// --- V2 ---
	reMode    = regexp.MustCompile(`\bMode:\s*Check\s*(In|Out),\s*visit:\s*(\d+)`)
	reVisit   = regexp.MustCompile(`\b(Entry|Exit) visit created\b`)
	reDebt    = regexp.MustCompile(`\bdebt:\s*(-?\d+)`)
	reMapping = regexp.MustCompile(`\bMapping device:\s*camera_(enter|entry|exit)_(\d+)`)
	// To'lov natijasi: "Vendotek exit 1: VRP failed: 01M777FQ (20000)", "FIN success: ...", "Payment outcome unconfirmed: ..."
	rePayResult = regexp.MustCompile(`(?i)\b(?:Vendotek|QR)\b[^\n]*?\b(VRP failed|FIN success|Payment outcome unconfirmed)\b:?\s*([A-Z0-9]+)?`)
	reFailsafe  = regexp.MustCompile(`(?i)connection is not alive,\s*opening relays`)
	// V2 rele qatori: "Relay exit 1: 1 - RelayWorker.cpp". Qiymat 1 = ochish, 0 = yopish/holat.
	reRelayV2 = regexp.MustCompile(`(?i)\bRelay\s+([a-z]+)\s*(\d+)?:\s*(\d+)\s*-\s*RelayWorker`)

	// Shlagbaumning jismoniy ochilishi. RelayWorker qatori ochilish deb faqat
	// tanasi bo'sh bo'lsa ("Relay exit 1:  - RelayWorker.cpp") yoki ochish
	// fe'li bo'lsa hisoblanadi. Aks holda bu shunchaki apparat holati.
	// RELAY_OPEN_RE env orqali obyekt log formatiga moslanadi. Darvoza matndan
	// (gateOf) topiladi, shuning uchun bu yerda guruh shart emas.
	reOpen = envRegexp("RELAY_OPEN_RE",
		`(?i)\bRelay\b[^\n]*?(?:-\s*RelayWorker\.cpp|Open(?:ed|ing)?|Switch(?:ed)?\s+on|Impulse|Pulse)\b`)

	// RelayWorker/Vendotek shovqini: ulanish xatolari, qayta urinishlar.
	// "Connection is closed" tarmoq xatosi — darvoza ochilishi EMAS.
	// V2: "Processing payment", "Device is busy", "Idle state" — to'lov jarayoni holati, ochilish EMAS.
	reRelayNoise = regexp.MustCompile(`(?i)\bConnection\s+(?:is\s+closed|is\s+not\s+connected|lost|refused|failed|error)\b|\bReconnect|\bTimed?\s?out\b|\bDisconnected\b|\bHeartbeat\b|\bProcessing payment\b|\bDevice is busy\b|\bIdle state\b|\bState is invalid\b`)

	// Pult (qorovul tugmasi). Obyektlarda log matni har xil — RELAY_REMOTE_RE
	// env orqali almashtiriladi. Signal bo'lmasa analyzer avto-to'lov
	// evristikasiga tayanadi, shuning uchun bu majburiy emas.
	// p24 loglarida "[operator()]" — bu C++ funksiya nomi, qorovul emas.
	// Shuning uchun "operator" faqat "opened by operator" shaklida qabul qilinadi.
	reRemote = envRegexp("RELAY_REMOTE_RE",
		`(?i)\b(?:remote|manual|pult)\b[^\n]*\bopen|\bOpen(?:ed|ing)?\s+(?:by|from)\s+(?:operator|guard|remote|pult|button)\b`)

	// Darvoza so'zlari ko'p tilli va sozlanadigan (GATE_ENTER_WORDS/GATE_EXIT_WORDS).
	// Har obyekt loglari o'z tilida bo'lishi mumkin — "exit 1", "chiqish 1", ...
	enterWords = gateWords("GATE_ENTER_WORDS", "enter,entry,kirish,in")
	exitWords  = gateWords("GATE_EXIT_WORDS", "exit,chiqish,out")
	// Darvoza nomi: so'z + ixtiyoriy raqam ("exit 1", "chiqish", "enter 2").
	reGate = buildGateRe(enterWords, exitWords)
	// Nomzod token: harf ham, raqam ham qatnashgan 5-10 belgi (pastda filtrlanadi)
	rePlateToken = regexp.MustCompile(`\b([A-Z0-9]+)\b`)
	// Dastur o'z logidagi vaqt: "20260703 12:59:02.065187 UTC"
	reAppTS = regexp.MustCompile(`^(\d{8} \d{2}:\d{2}:\d{2}\.\d+ [A-Z]+)\s*`)
	// Docker "--timestamps" rejimida qator boshiga qo'shiladigan RFC3339Nano vaqt
	reDockerTS = regexp.MustCompile(`^(\S+)\s`)
)

const appTSLayout = "20060102 15:04:05.000000 MST"

func envRegexp(key, def string) *regexp.Regexp {
	if v := os.Getenv(key); v != "" {
		if re, err := regexp.Compile(v); err == nil {
			return re
		}
	}
	return regexp.MustCompile(def)
}

// Clean Docker "--timestamps" prefiksini olib tashlaydi (kontekst ko'rinishi uchun).
func Clean(line string) string {
	line = strings.TrimRight(line, "\r\n")
	if m := reDockerTS.FindStringSubmatch(line); m != nil {
		if _, err := time.Parse(time.RFC3339Nano, m[1]); err == nil {
			return strings.TrimPrefix(line, m[0])
		}
	}
	return line
}

// Parse bitta log qatorini tekshiradi. Tanish hodisa bo'lmasa nil qaytaradi.
func Parse(container, line string) *Event {
	_, ev := Detect(container, line)
	return ev
}

// tsMsg qatordan vaqtni (Docker/dastur/hozirgi) va Docker prefiksisiz matnni ajratadi.
func tsMsg(line string) (time.Time, string) {
	line = strings.TrimRight(line, "\r\n")
	ts := time.Now()
	msg := line
	if m := reDockerTS.FindStringSubmatch(line); m != nil {
		if t, err := time.Parse(time.RFC3339Nano, m[1]); err == nil {
			ts = t
			msg = strings.TrimPrefix(line, m[0])
		}
	}
	if m := reAppTS.FindStringSubmatch(msg); m != nil {
		if t, err := time.Parse(appTSLayout, m[1]); err == nil {
			ts = t
		}
	}
	return ts, msg
}

// TimeOf qatorning log vaqtini qaytaradi (detektor korrelyatsiyasi uchun).
func TimeOf(line string) time.Time { t, _ := tsMsg(line); return t }

// GateOf va ExtractPlate — detektor uchun ochiq yordamchilar.
func GateOf(msg string) string       { return gateOf(msg) }
func ExtractPlate(msg string) string { return extractPlate(msg) }

// Detect qatorni tahlil qilib, YORLIQ (inspector/detektor uchun) va hodisani
// qaytaradi. Yorliq: "ANPR"/"GATEWAY"/"PERMIT"/"POS"/"OPEN"/"REMOTE"/"NOISE"/"".
// Hodisa bo'lmasa ev == nil (masalan "NOISE" yoki "" — tanilmagan qator).
// Vaqt ustuvorligi: dastur o'z vaqti (eng aniq) -> Docker vaqti -> hozirgi vaqt.
func Detect(container, line string) (kind string, ev *Event) {
	ts, msg := tsMsg(line)

	if m := reANPR.FindStringSubmatch(msg); m != nil {
		return "ANPR", &Event{Type: EventANPR, Timestamp: ts, Container: container, Plate: strings.ToUpper(m[1]), Raw: msg}
	}
	// --- V2 qatorlari (aniq shakl, avval tekshiriladi) ---
	if m := reMode.FindStringSubmatch(msg); m != nil {
		dir := "enter"
		if strings.EqualFold(m[1], "Out") {
			dir = "exit"
		}
		v, _ := strconv.Atoi(m[2])
		return "MODE", &Event{Type: EventMode, Timestamp: ts, Container: container, Gate: dir + " 1", Visit: v, Raw: msg}
	}
	if m := reVisit.FindStringSubmatch(msg); m != nil {
		dir := "enter"
		if strings.EqualFold(m[1], "Exit") {
			dir = "exit"
		}
		return "VISIT", &Event{Type: EventVisit, Timestamp: ts, Container: container, Gate: dir + " 1", Raw: msg}
	}
	if m := rePayResult.FindStringSubmatch(msg); m != nil {
		res := "failed"
		switch strings.ToLower(m[1]) {
		case "fin success":
			res = "success"
		case "payment outcome unconfirmed":
			res = "unconfirmed"
		}
		return "PAYMENT", &Event{Type: EventPayment, Timestamp: ts, Container: container, Gate: gateOf(msg), Plate: strings.ToUpper(m[2]), Result: res, Raw: msg}
	}
	if reFailsafe.MatchString(msg) {
		return "FAILSAFE", &Event{Type: EventFailsafe, Timestamp: ts, Container: container, Raw: msg}
	}
	if m := reMapping.FindStringSubmatch(msg); m != nil {
		return "MAPPING", &Event{Type: EventMapping, Timestamp: ts, Container: container, Gate: canonGate(m[1], m[2]), Raw: msg}
	}
	if m := reDebt.FindStringSubmatch(msg); m != nil {
		d, _ := strconv.Atoi(m[1])
		return "DEBT", &Event{Type: EventDebt, Timestamp: ts, Container: container, Debt: d, Raw: msg}
	}
	if m := reRelayV2.FindStringSubmatch(msg); m != nil && isGateWord(m[1]) {
		if m[3] != "1" {
			return "NOISE", nil // 0 = yopish yoki holat — ochilish emas
		}
		return "OPEN", &Event{Type: EventOpen, Timestamp: ts, Container: container, Gate: canonGate(m[1], m[2]), Raw: msg}
	}
	if reGateway.MatchString(msg) {
		return "GATEWAY", midStep(EventGateway, ts, container, msg)
	}
	if rePermit.MatchString(msg) {
		return "PERMIT", midStep(EventPermit, ts, container, msg)
	}
	// Apparat shovqini hech qachon ochilish emas — qolgan qoidalardan oldin kesamiz.
	if reRelayNoise.MatchString(msg) {
		return "NOISE", nil
	}
	if m := rePOS.FindStringSubmatch(msg); m != nil {
		amt, _ := strconv.Atoi(m[1])
		return "POS", &Event{
			Type: EventPOS, Timestamp: ts, Container: container,
			Gate: gateOf(msg), Plate: extractPlate(msg), Amount: amt, Raw: msg,
		}
	}
	if reOpen.MatchString(msg) {
		return "OPEN", &Event{
			Type: EventOpen, Timestamp: ts, Container: container,
			Gate: gateOf(msg), Plate: extractPlate(msg), Raw: msg,
		}
	}
	if reRemote.MatchString(msg) {
		return "REMOTE", &Event{Type: EventRemote, Timestamp: ts, Container: container, Gate: gateOf(msg), Raw: msg}
	}
	return "", nil
}

// midStep oraliq qadam (GATEWAY/PERMIT) hodisasini yasaydi; qatorda raqam
// bo'lsa oladi, bo'lmasa analyzer eng so'nggi ochiq sessiyaga bog'laydi.
func midStep(t EventType, ts time.Time, container, msg string) *Event {
	return &Event{Type: t, Timestamp: ts, Container: container, Plate: extractPlate(msg), Raw: msg}
}

// gateWords env'dan (yoki standartdan) darvoza so'zlari ro'yxatini o'qiydi.
func gateWords(key, def string) []string {
	v := os.Getenv(key)
	if strings.TrimSpace(v) == "" {
		v = def
	}
	var out []string
	for _, w := range strings.Split(v, ",") {
		if w = strings.TrimSpace(strings.ToLower(w)); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// buildGateRe barcha kirish/chiqish so'zlaridan bitta regex yasaydi: "so'z [raqam]".
// Uzunroq so'zlar avval sinovdan o'tsin uchun uzunligi bo'yicha saralanadi.
func buildGateRe(enter, exit []string) *regexp.Regexp {
	all := append(append([]string{}, enter...), exit...)
	sort.Slice(all, func(i, j int) bool { return len(all[i]) > len(all[j]) })
	for i := range all {
		all[i] = regexp.QuoteMeta(all[i])
	}
	if len(all) == 0 {
		all = []string{"enter", "exit"}
	}
	return regexp.MustCompile(`(?i)\b(` + strings.Join(all, "|") + `)\b\s*#?(\d+)?`)
}

// isGateWord — so'z kirish yoki chiqish ro'yxatida bormi.
func isGateWord(w string) bool {
	w = strings.ToLower(w)
	for _, x := range append(append([]string{}, enterWords...), exitWords...) {
		if x == w {
			return true
		}
	}
	return false
}

// gateOf matndan darvozani topib kanonik "enter N" / "exit N" ko'rinishida qaytaradi.
func gateOf(msg string) string {
	m := reGate.FindStringSubmatch(msg)
	if m == nil {
		return ""
	}
	return canonGate(m[1], m[2])
}

// canonGate so'z + raqamni kanonik darvoza nomiga aylantiradi. So'z kirish
// ro'yxatida bo'lsa "enter", aks holda "exit". Raqam bo'lmasa "1".
func canonGate(word, num string) string {
	w := strings.ToLower(word)
	dir := "exit"
	for _, e := range enterWords {
		if e == w {
			dir = "enter"
			break
		}
	}
	if num == "" {
		num = "1"
	}
	return dir + " " + num
}

func extractPlate(msg string) string {
	for _, m := range rePlateToken.FindAllStringSubmatch(msg, -1) {
		p := m[1]
		if len(p) < 5 || len(p) > 10 {
			continue
		}
		var hasLetter, hasDigit bool
		for _, r := range p {
			if r >= 'A' && r <= 'Z' {
				hasLetter = true
			}
			if r >= '0' && r <= '9' {
				hasDigit = true
			}
		}
		// Raqam bo'lishi uchun harf HAM, raqam HAM qatnashishi shart —
		// bu "DEBUG", "WARN" kabi so'zlarni xato tanishni oldini oladi.
		if hasLetter && hasDigit {
			return p
		}
	}
	return ""
}
