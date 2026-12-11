package analyzer

import (
	"bufio"
	"os"
	"testing"

	"parkpulse/backend/internal/parser"
)

// Testlar haqiqiy V2 gateway log formatidagi qatorlar bilan yoziladi
// (raqamlar o'ylab topilgan). Har qator parser.Detect'dan o'tadi — xuddi ishlab
// turgan tizimdagidek.

const ctr = "p24gui-v2"

type rec struct {
	msgs []Message
}

// feed qatorlarni parser -> analyzer orqali o'tkazadi va chiqqan xabarlarni yig'adi.
func feed(a *Analyzer, r *rec, lines ...string) {
	for _, l := range lines {
		if _, ev := parser.Detect(ctr, l); ev != nil {
			a.handle(ev)
		}
		for {
			select {
			case m := <-a.Out:
				r.msgs = append(r.msgs, m)
				continue
			default:
			}
			break
		}
	}
}

func (r *rec) opens() []OpenEvent {
	var out []OpenEvent
	for _, m := range r.msgs {
		if m.Type == "open" {
			out = append(out, m.Data.(OpenEvent))
		}
	}
	return out
}

func (r *rec) passes() []PassEvent {
	var out []PassEvent
	for _, m := range r.msgs {
		if m.Type == "pass" {
			out = append(out, m.Data.(PassEvent))
		}
	}
	return out
}

func wantKinds(t *testing.T, r *rec, kinds ...OpenKind) []OpenEvent {
	t.Helper()
	os := r.opens()
	if len(os) != len(kinds) {
		t.Fatalf("ochilishlar soni = %d, kutilgan %d: %+v", len(os), len(kinds), os)
	}
	for i, k := range kinds {
		if os[i].Kind != k {
			t.Fatalf("ochilish[%d] = %q, kutilgan %q", i, os[i].Kind, k)
		}
	}
	return os
}

// Bitta mashinaning o'qilishi (visit 0 yoki 1), V2 formatida.
func read(ts, plate, mode, visit string) []string {
	return []string{
		ts + " UTC 1 DEBUG [operator()] -------------- " + plate + " -------------- - GatewayPlugin.cc:219",
		ts + " UTC 1 DEBUG [operator()] Mode: Check " + mode + ", visit: " + visit + " - GatewayPlugin.cc:220",
	}
}

func lines(groups ...[]string) []string {
	var out []string
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// Bepul chiqish: kamera mashinani 2 marta o'qidi (2 ta rele buyrug'i), keyin o'tib ketdi.
// Kutiladi: BITTA "exit" ochilish, 1 takroriy, Exited=1.
func TestV2FreeExitWithDuplicateReads(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r, lines(
		read("20261211 14:33:49.886471", "01H126WB", "Out", "0"),
		[]string{
			"20261211 14:33:49.886582 UTC 1 DEBUG [operator()] In flight mode started - GatewayPlugin.cc:252",
			"20261211 14:33:49.941562 UTC 1 DEBUG [operator()] Current permit found and assigned - GatewayPlugin.cc:264",
			"20261211 14:33:49.942001 UTC 1 DEBUG [operator()] Mapping device: camera_exit_1 - GatewayPlugin.cc:607",
			"20261211 14:33:50.942400 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31",
		},
		read("20261211 14:33:51.286908", "01H126WB", "Out", "0"),
		[]string{"20261211 14:33:52.345825 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31"},
		read("20261211 14:34:03.232776", "01H126WB", "Out", "1"),
		[]string{"20261211 14:34:03.300000 UTC 1 DEBUG [operator()] Exit visit created - GatewayPlugin.cc:413"},
	)...)
	os := wantKinds(t, r, KindExit)
	if os[0].Plate != "01H126WB" || os[0].Gate != "exit 1" {
		t.Fatalf("open = %+v", os[0])
	}
	if a.stats.DuplicateOpens != 1 || a.stats.Exited != 1 || a.stats.Entered != 0 {
		t.Fatalf("stats = %+v", a.stats)
	}
	ps := r.passes()
	if len(ps) != 1 || ps[0].LatencyMs < 1055 || ps[0].LatencyMs > 1057 {
		t.Fatalf("pass = %+v", ps)
	}
	if b := ps[0].Breakdown; b == nil || b.DbMs < 54 || b.DbMs > 56 {
		t.Fatalf("breakdown = %+v", ps[0].Breakdown)
	}
}

func TestV2Entry(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r, lines(
		read("20261211 14:33:55.783927", "01671ZLA", "In", "0"),
		[]string{
			"20261211 14:33:55.803382 UTC 1 DEBUG [operator()] Current permit not found - GatewayPlugin.cc:268",
			"20261211 14:33:55.872400 UTC 1 DEBUG [operator()] Permit created - GatewayPlugin.cc:305",
			"20261211 14:33:56.873365 UTC 30 DEBUG [handleCommand] Relay enter 1: 1 - RelayWorker.cpp:31",
		},
		read("20261211 14:34:00.100000", "01671ZLA", "In", "1"),
		[]string{
			"20261211 14:34:00.180000 UTC 1 DEBUG [operator()] Permit refreshed after discount, debt: 0 - GatewayPlugin.cc:328",
			"20261211 14:34:00.200000 UTC 1 DEBUG [operator()] Entry visit created - GatewayPlugin.cc:350",
		},
	)...)
	wantKinds(t, r, KindEntry)
	if a.stats.Entered != 1 || a.stats.Exited != 0 {
		t.Fatalf("stats = %+v", a.stats)
	}
	tr := a.Traffic()
	var enter int
	for _, p := range tr {
		enter += p.Enter
	}
	if enter != 1 {
		t.Fatalf("traffic enter = %d", enter)
	}
}

// Qarzi bor: POS'da to'lov so'raldi, "Processing payment" (ochilish EMAS), keyin rele.
func TestV2PaidExit(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r, lines(
		read("20261211 10:00:00.000000", "01F099UC", "Out", "0"),
		[]string{
			"20261211 10:00:00.050000 UTC 1 DEBUG [operator()] Current permit found and assigned - GatewayPlugin.cc:264",
			"20261211 10:00:00.060000 UTC 1 DEBUG [operator()] Permit refreshed, debt: 20000 - GatewayPlugin.cc:418",
			"20261211 10:00:00.100000 UTC 27 DEBUG [makePayment] Vendotek exit 1: Requesting payment: 01F099UC (20000) - POSWorker.cpp:69",
			"20261211 10:00:00.100100 UTC 28 DEBUG [makePayment] QR exit 1: Requesting payment: 01F099UC (20000) - POSWorker.cpp:69",
			"20261211 10:00:00.200000 UTC 27 WARN  Vendotek exit 1: Processing payment: 01F099UC (20000) - POSWorker.cpp:87",
			"20261211 10:00:03.000000 UTC 27 DEBUG [handleCommand] Vendotek exit 1: Device is busy (01F099UC) - POSWorker.cpp:47",
			"20261211 10:00:15.000000 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31",
		},
	)...)
	os := wantKinds(t, r, KindPaid)
	if os[0].Amount != 20000 || os[0].Debt != 20000 {
		t.Fatalf("open = %+v", os[0])
	}
	ps := r.passes()
	if len(ps) != 1 || !ps[0].AutoPay {
		t.Fatalf("to'lov kutilgan o'tish o'rtachaga kirmasligi kerak: %+v", ps)
	}
	if a.stats.AvgLatencyMs != 0 {
		t.Fatalf("avg = %v", a.stats.AvgLatencyMs)
	}
}

func TestV2Violation(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r, lines(
		read("20261211 10:00:00.000000", "01A111AA", "Out", "0"),
		[]string{
			"20261211 10:00:00.060000 UTC 1 DEBUG [operator()] Permit refreshed, debt: 5000 - GatewayPlugin.cc:418",
			"20261211 10:00:01.000000 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31",
		},
	)...)
	os := wantKinds(t, r, KindViolation)
	if os[0].Debt != 5000 || os[0].Raw == "" {
		t.Fatalf("open = %+v", os[0])
	}
	if a.stats.GhostCount != 1 {
		t.Fatalf("ghost_count = %d", a.stats.GhostCount)
	}
}

func TestV2Failsafe(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r,
		"20261210 18:55:24.843650 UTC 1 WARN  Parking24 connection is not alive, opening relays - GatewayPlugin.cc:58",
		"20261210 18:55:25.844044 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31",
		"20261210 18:55:25.845066 UTC 30 DEBUG [handleCommand] Relay enter 1: 1 - RelayWorker.cpp:31",
	)
	wantKinds(t, r, KindFailsafe, KindFailsafe)
}

func TestV2Ghost(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r, "20261211 03:00:00.000000 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31")
	wantKinds(t, r, KindGhost)
}

// Kirishdagi mashina chiqish relesiga bog'lanmasligi kerak.
func TestV2EntryCarNotUsedForExitRelay(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r, lines(
		read("20261211 10:00:00.000000", "01B222BB", "In", "0"),
		[]string{"20261211 10:00:01.000000 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31"},
	)...)
	wantKinds(t, r, KindGhost)
}

func TestV2TwoCarsSameGate(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r, lines(
		read("20261211 10:00:00.000000", "01C333CC", "Out", "0"),
		[]string{"20261211 10:00:01.000000 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31"},
		read("20261211 10:00:05.000000", "01D444DD", "Out", "0"),
		[]string{"20261211 10:00:06.000000 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31"},
	)...)
	os := wantKinds(t, r, KindExit, KindExit)
	if os[0].Plate != "01C333CC" || os[1].Plate != "01D444DD" {
		t.Fatalf("opens = %+v", os)
	}
}

// Bitta mashina kirib, keyin chiqib ketadi — ikki alohida sessiya.
func TestV2SamePlateEnterThenExit(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r, lines(
		read("20261211 10:00:00.000000", "01E555EE", "In", "0"),
		[]string{"20261211 10:00:01.000000 UTC 30 DEBUG [handleCommand] Relay enter 1: 1 - RelayWorker.cpp:31"},
		read("20261211 10:00:04.000000", "01E555EE", "In", "1"),
		[]string{"20261211 10:00:04.100000 UTC 1 DEBUG [operator()] Entry visit created - GatewayPlugin.cc:350"},
		read("20261211 10:20:00.000000", "01E555EE", "Out", "0"),
		[]string{"20261211 10:20:01.000000 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31"},
		read("20261211 10:20:04.000000", "01E555EE", "Out", "1"),
		[]string{"20261211 10:20:04.100000 UTC 1 DEBUG [operator()] Exit visit created - GatewayPlugin.cc:413"},
	)...)
	wantKinds(t, r, KindEntry, KindExit)
	if a.stats.Entered != 1 || a.stats.Exited != 1 {
		t.Fatalf("stats = %+v", a.stats)
	}
}

// Rele "0" qiymati va TCP xato qatorlari ochilish emas (eski detector shularni o'rgangan edi).
func TestV2NoiseIsNotOpen(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r,
		"20261211 10:00:00.000000 UTC 31 DEBUG [handleCommand] Relay exit 1: 0 - RelayWorker.cpp:31",
		"20261210 02:52:29.250917 UTC 56 DEBUG [sendInLoop] Connection is not connected,give up sending - TcpConnectionImpl.cc:409",
		"20261211 10:00:00.200000 UTC 27 WARN  Vendotek exit 1: Processing payment: 01F099UC (20000) - POSWorker.cpp:87",
		"20261211 10:00:00.300000 UTC 27 WARN  Vendotek exit 1: Idle state - POSWorker.cpp:95",
		"20261211 10:00:00.400000 UTC 30 WARN  Relay enter 1: QYF timeout - RelayWorker.cpp:58",
	)
	wantKinds(t, r)
}

// V1 loglari (MODE/VISIT yo'q): ANPR + POS + bo'sh tanali rele qatori.
func TestV1PaidAndEntry(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r,
		"20260703 12:59:02.065187 UTC 1 DEBUG [operator()] -------------- 01M635ZB -------------- - GatewayPlugin.cc:178",
		"20260703 13:00:28.395886 UTC 1 DEBUG [makePayment] Vendotek exit 1: Requesting payment: 01M635ZB (20000) - POSWorker.cpp:67",
		"20260703 13:00:29.100000 UTC 1 DEBUG [openGate] Relay exit 1:  - RelayWorker.cpp:33",
		"20260703 13:05:00.000000 UTC 1 DEBUG [operator()] -------------- 01N777NN -------------- - GatewayPlugin.cc:178",
		"20260703 13:05:01.000000 UTC 1 DEBUG [openGate] Relay enter 1:  - RelayWorker.cpp:33",
	)
	os := wantKinds(t, r, KindPaid, KindEntry)
	if os[0].Plate != "01M635ZB" || os[1].Plate != "01N777NN" {
		t.Fatalf("opens = %+v", os)
	}
	var enter, exit int
	for _, p := range a.traffic {
		enter += p.Enter
		exit += p.Exit
	}
	if enter != 1 || exit != 1 {
		t.Fatalf("V1 trafik: enter=%d exit=%d", enter, exit)
	}
}

// Terminal "VRP failed" dedi, lekin keyin rele ochildi — violation, to'lov statistikasida failed.
func TestV2PaymentFailedThenOpened(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r, lines(
		read("20261211 14:25:26.303318", "01M777FQ", "Out", "0"),
		[]string{
			"20261211 14:25:26.400000 UTC 27 DEBUG [makePayment] Vendotek exit 1: Requesting payment: 01M777FQ (20000) - POSWorker.cpp:69",
			"20261211 14:25:43.474559 UTC 27 DEBUG [operator()] Vendotek exit 1: VRP failed: 01M777FQ (20000) - VTKPOSWorker.cpp:113",
		},
		read("20261211 14:35:00.000000", "01M777FQ", "Out", "0"), // mashina turibdi, kamera qayta o'qiydi
		read("20261211 14:42:41.627575", "01M777FQ", "Out", "0"),
		[]string{"20261211 14:42:44.056084 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31"},
	)...)
	os := wantKinds(t, r, KindViolation)
	if os[0].Payment != "failed" || os[0].Amount != 20000 {
		t.Fatalf("open = %+v", os[0])
	}
	if a.stats.Payments["requested"] != 1 || a.stats.Payments["failed"] != 1 {
		t.Fatalf("payments = %v", a.stats.Payments)
	}
}

func TestV2PaymentSuccess(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r, lines(
		read("20261211 10:00:00.000000", "01K888KK", "Out", "0"),
		[]string{
			"20261211 10:00:00.100000 UTC 27 DEBUG [makePayment] Vendotek exit 1: Requesting payment: 01K888KK (15000) - POSWorker.cpp:69",
			"20261211 10:00:09.000000 UTC 27 DEBUG [operator()] Vendotek exit 1: FIN success: 01K888KK (15000):  - VTKPOSWorker.cpp:181",
			"20261211 10:00:10.000000 UTC 31 DEBUG [handleCommand] Relay exit 1: 1 - RelayWorker.cpp:31",
		},
	)...)
	os := wantKinds(t, r, KindPaid)
	if os[0].Payment != "success" {
		t.Fatalf("open = %+v", os[0])
	}
}

// Rele aloqasi yo'q — gateway har soniyada qayta yuboradi: bitta ghost, qolgani takroriy.
func TestV2OrphanBurstCountedOnce(t *testing.T) {
	a, r := New(), &rec{}
	feed(a, r,
		"20261211 14:42:40.941641 UTC 30 DEBUG [handleCommand] Relay enter 1: 1 - RelayWorker.cpp:31",
		"20261211 14:42:41.941983 UTC 30 DEBUG [handleCommand] Relay enter 1: 1 - RelayWorker.cpp:31",
		"20261211 14:42:42.942322 UTC 30 DEBUG [handleCommand] Relay enter 1: 1 - RelayWorker.cpp:31",
		"20261211 14:42:43.942687 UTC 30 DEBUG [handleCommand] Relay enter 1: 1 - RelayWorker.cpp:31",
	)
	wantKinds(t, r, KindGhost)
	if a.stats.DuplicateOpens != 3 {
		t.Fatalf("dup = %d", a.stats.DuplicateOpens)
	}
}

// Haqiqiy log faylni o'tkazib natijani ko'rsatadi (faqat PP_REPLAY berilganda):
//
//	docker logs --since 6h p24gui-v2 > /tmp/gw.log 2>&1
//	PP_REPLAY=/tmp/gw.log go test ./internal/analyzer -run Replay -v
func TestReplay(t *testing.T) {
	path := os.Getenv("PP_REPLAY")
	if path == "" {
		t.Skip("PP_REPLAY berilmagan")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	a, r := New(), &rec{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		feed(a, r, sc.Text())
		r.msgs = r.msgs[:0]
	}
	t.Logf("Kirdi=%d Chiqdi=%d  ochilishlar=%v  takroriy=%d  o'tishlar=%d  o'rtacha=%.0fms  to'lovlar=%v",
		a.stats.Entered, a.stats.Exited, a.stats.Opens, a.stats.DuplicateOpens, a.stats.TotalPasses, a.stats.AvgLatencyMs, a.stats.Payments)
}
