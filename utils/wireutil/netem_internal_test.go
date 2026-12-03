package wireutil

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
)

// The tables are iproute2's normal.dist, pareto.dist and paretonormal.dist, entry for entry: the sha256
// of their 4096 values as little-endian int16, and three entries of each.
func TestDistributionTables(t *testing.T) {
	want := map[string]struct {
		sum                  string
		first, middle, final int16
	}{
		"normal":       {"ea496767068d0be9eb46cb69ee90470105525b9090a6d479dadf04db0f3d44a5", -32768, 0, 28858},
		"pareto":       {"bb133e76721f7df4fd75dd647aad368fa8e9eaf9b9797fc8d208dde5f9ffbd2a", -5461, -2622, 32767},
		"paretonormal": {"ca372e5f4871aa11f38e71c82bd18e074e068f0704291e8a859ebd1aaee2f9f1", -12305, -1966, 31789},
	}
	for name, w := range want {
		table, err := distributionTable(name)
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 2*len(table))
		for i, v := range table {
			binary.LittleEndian.PutUint16(b[2*i:], uint16(v))
		}
		sum := sha256.Sum256(b)
		if len(table) != 4096 || hex.EncodeToString(sum[:]) != w.sum || table[0] != w.first || table[2048] != w.middle || table[4095] != w.final {
			t.Errorf("%s: %d entries, %d %d %d, sha256 %x; want iproute2's", name, len(table), table[0], table[2048], table[4095], sum)
		}
	}
	if _, err := distributionTable("uniform"); err == nil {
		t.Errorf("took a distribution iproute2 has no table for")
	}
}

func TestBuildNetemOptions(t *testing.T) {
	q, err := (&Shaping{Delay: "20ms", Jitter: "5ms", Distribution: "pareto"}).BuildQdisc(7)
	if err != nil {
		t.Fatal(err)
	}
	n := q.(*netem)
	if n.Attrs().Handle != tableNetemRoot || len(n.table) != 4096 || n.ge != nil || n.slot != (netemSlot{}) {
		t.Errorf("a netem with a distribution built as %+v, handle %x", n, n.Attrs().Handle)
	}

	// tc's defaults: r 100% less p, 1-h 100%, which is h 0, and 1-k 0%.
	q, err = (&Shaping{Gemodel: &Gemodel{P: "1%"}}).BuildQdisc(7)
	if err != nil {
		t.Fatal(err)
	}
	n = q.(*netem)
	if g := n.ge; n.Attrs().Handle != shapingHandle || g == nil || g.p != fraction(1) || g.r != fraction(99) || g.h != 0 || g.k1 != 0 || n.Loss != 0 {
		t.Errorf("gemodel p alone built as %+v", n.ge)
	}
	q, err = (&Shaping{Gemodel: &Gemodel{P: "2%", R: "25%", OneMinusH: "80%", OneMinusK: "0.5%"}}).BuildQdisc(7)
	if err != nil {
		t.Fatal(err)
	}
	if g := q.(*netem).ge; g.p != fraction(2) || g.r != fraction(25) || g.h != math.MaxUint32-fraction(80) || g.k1 != fraction(0.5) {
		t.Errorf("gemodel built as %+v", g)
	}
	if fraction(1) != 42949673 || fraction(100) != math.MaxUint32 {
		t.Errorf("1%% and 100%% as %d and %d, not as tc sends them", fraction(1), fraction(100))
	}

	q, err = (&Shaping{Slot: &Slot{MinDelay: "1ms", MaxDelay: "2.5ms", Packets: 10, Bytes: 15000}}).BuildQdisc(7)
	if err != nil {
		t.Fatal(err)
	}
	if s := q.(*netem).slot; s != (netemSlot{minDelay: 1e6, maxDelay: 2.5e6, packets: 10, bytes: 15000}) {
		t.Errorf("slot built as %+v", s)
	}
	q, _ = (&Shaping{Slot: &Slot{MinDelay: "4ms"}}).BuildQdisc(7)
	if s := q.(*netem).slot; s != (netemSlot{minDelay: 4e6, maxDelay: 4e6}) {
		t.Errorf("slot without max_delay built as %+v, want the max its min", s)
	}

	bad := []struct {
		want string
		s    *Shaping
	}{
		{"a distribution needs a jitter", &Shaping{Delay: "10ms", Distribution: "normal"}},
		{`distribution "gamma": normal, pareto or paretonormal`, &Shaping{Delay: "10ms", Jitter: "1ms", Distribution: "gamma"}},
		{"gemodel takes the place of loss and loss_correlation", &Shaping{Loss: "1%", Gemodel: &Gemodel{P: "1%"}}},
		{"gemodel takes the place of loss and loss_correlation", &Shaping{LossCorrelation: "25%", Gemodel: &Gemodel{P: "1%"}}},
		{`gemodel r: "150%" is not a percentage`, &Shaping{Gemodel: &Gemodel{P: "1%", R: "150%"}}},
		{"gemodel needs p", &Shaping{Gemodel: &Gemodel{R: "10%"}}},
		{"gemodel 1-h needs r", &Shaping{Gemodel: &Gemodel{P: "1%", OneMinusH: "50%"}}},
		{"gemodel 1-k needs 1-h", &Shaping{Gemodel: &Gemodel{P: "1%", R: "10%", OneMinusK: "1%"}}},
		{"slot max_delay 1ms is under its min_delay 2ms", &Shaping{Slot: &Slot{MinDelay: "2ms", MaxDelay: "1ms"}}},
		{"slot needs a min_delay", &Shaping{Slot: &Slot{Packets: 4}}},
		{"slot packets -1 is not a count", &Shaping{Slot: &Slot{MinDelay: "1ms", Packets: -1}}},
		{"slot min_delay", &Shaping{Slot: &Slot{MinDelay: "1"}}},
		{"distribution is a netem's", &Shaping{Qdisc: "tbf", Rate: "1mbit", Distribution: "normal"}},
		{"gemodel is a netem's", &Shaping{Qdisc: "tbf", Rate: "1mbit", Gemodel: &Gemodel{P: "1%"}}},
		{"slot is a netem's", &Shaping{Qdisc: "tbf", Rate: "1mbit", Slot: &Slot{MinDelay: "1ms"}}},
	}
	for _, c := range bad {
		if _, err := c.s.BuildQdisc(1); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want one saying %q", c.s, err, c.want)
		}
	}
}

// options lay out the library's attributes as the library does, and the three it leaves out as the
// kernel reads them; the slots always go, all zeros when there are none.
func TestNetemOptionsLayout(t *testing.T) {
	q, err := (&Shaping{Delay: "10ms", Jitter: "2ms", DelayCorrelation: "25%", Distribution: "normal", Rate: "10mbit",
		Gemodel: &Gemodel{P: "1%", R: "10%"}, Slot: &Slot{MinDelay: "1ms", MaxDelay: "3ms", Packets: 5, Bytes: 6000}}).BuildQdisc(3)
	if err != nil {
		t.Fatal(err)
	}
	n := q.(*netem)
	attrs := parseOptions(t, n.options())
	native := nl.NativeEndian()
	if corr, ok := attrs[nl.TCA_NETEM_CORR]; !ok || nl.DeserializeTcNetemCorr(corr).DelayCorr != n.DelayCorr {
		t.Errorf("the delay correlation did not go as the library sends it")
	}
	if rate, ok := attrs[nl.TCA_NETEM_RATE]; !ok || nl.DeserializeTcNetemRate(rate).Rate != 1250000 {
		t.Errorf("the rate did not go as the library sends it")
	}
	table, ok := attrs[nl.TCA_NETEM_DELAY_DIST]
	if !ok || len(table) != 2*4096 || int16(native.Uint16(table[0:])) != -32768 || int16(native.Uint16(table[2*4095:])) != 28858 {
		t.Errorf("the table went as %d bytes", len(table))
	}
	loss, ok := attrs[nl.TCA_NETEM_LOSS]
	if !ok {
		t.Fatalf("no loss model")
	}
	inner, err := nl.ParseRouteAttr(loss)
	if err != nil || len(inner) != 1 || inner[0].Attr.Type != netemLossGE || len(inner[0].Value) != 16 ||
		native.Uint32(inner[0].Value[0:]) != fraction(1) || native.Uint32(inner[0].Value[4:]) != fraction(10) ||
		native.Uint32(inner[0].Value[8:]) != 0 || native.Uint32(inner[0].Value[12:]) != 0 {
		t.Errorf("the loss model went as %v, %v", inner, err)
	}
	slot, ok := attrs[tcaNetemSlot]
	if !ok || len(slot) != 40 || native.Uint64(slot[0:]) != 1e6 || native.Uint64(slot[8:]) != 3e6 ||
		native.Uint32(slot[16:]) != 5 || native.Uint32(slot[20:]) != 6000 || native.Uint64(slot[24:]) != 0 || native.Uint64(slot[32:]) != 0 {
		t.Errorf("the slots went as %v", slot)
	}

	q, _ = (&Shaping{Delay: "10ms", Loss: "1%"}).BuildQdisc(3)
	attrs = parseOptions(t, q.(*netem).options())
	if _, ok := attrs[nl.TCA_NETEM_LOSS]; ok {
		t.Errorf("a random loss sent a loss model, which would keep the netem from going back to random")
	}
	if _, ok := attrs[nl.TCA_NETEM_DELAY_DIST]; ok {
		t.Errorf("a netem without a distribution sent a table")
	}
	if slot := attrs[tcaNetemSlot]; len(slot) != 40 || strings.Trim(string(slot), "\x00") != "" {
		t.Errorf("a netem without slots sent %v, want 40 zero bytes", slot)
	}
}

// parseOptions reads TCA_OPTIONS as the kernel does: tc_netem_qopt, then the attributes.
func parseOptions(t *testing.T, options *nl.RtAttr) map[uint16][]byte {
	t.Helper()
	b := options.Serialize()[4:]
	if q := nl.DeserializeTcNetemQopt(b); q.Limit == 0 {
		t.Fatalf("no tc_netem_qopt first")
	}
	list, err := nl.ParseRouteAttr(b[nl.SizeofTcNetemQopt:])
	if err != nil {
		t.Fatal(err)
	}
	out := map[uint16][]byte{}
	for _, a := range list {
		out[a.Attr.Type] = a.Value
	}
	return out
}

// A netem's handle tells whether it has a table; under a cable it changes in place within its pair.
func TestChildHandles(t *testing.T) {
	plain, _ := (&Shaping{Delay: "10ms"}).BuildQdisc(1)
	table, _ := (&Shaping{Delay: "10ms", Jitter: "1ms", Distribution: "normal"}).BuildQdisc(1)
	tbf, _ := (&Shaping{Qdisc: "tbf", Rate: "1mbit"}).BuildQdisc(1)
	for _, c := range []struct {
		q             netlink.Qdisc
		first, second uint32
	}{{plain, childHandle["netem"], otherNetem}, {table, tableNetem, otherTableNetem}, {tbf, childHandle["tbf"], childHandle["tbf"]}} {
		if f, s := childHandles(c.q); f != c.first || s != c.second {
			t.Errorf("%s: handles %x and %x, want %x and %x", c.q.Type(), f, s, c.first, c.second)
		}
	}
	if asNetem(plain) == nil || asNetem(tbf) != nil || asNetem(&netlink.Netem{}) == nil {
		t.Errorf("asNetem does not find the library's netem")
	}
}

func TestPerPacketOptions(t *testing.T) {
	for s, want := range map[*Shaping]bool{
		{Gemodel: &Gemodel{P: "1%"}}:                                 true,
		{Slot: &Slot{MinDelay: "1ms", Packets: 4}}:                   true,
		{Slot: &Slot{MinDelay: "1ms", Bytes: 3000}}:                  true,
		{Slot: &Slot{MinDelay: "1ms"}}:                               false,
		{Delay: "10ms", Jitter: "1ms", Distribution: "paretonormal"}: false,
	} {
		if s.PerPacket() != want {
			t.Errorf("%s: per packet %v, want %v", s, !want, want)
		}
	}
}

// A shaping without the three options leaves on a link what the netlink library left before them,
// attribute for attribute as the kernel dumps them and as tc shows them, but for tc's random seed.
func TestNetemLikeTheLibrary(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	if _, err := exec.LookPath("tc"); err != nil {
		t.Skip("Test reads the qdiscs with tc")
	}
	name := "nmtest82"
	if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}); err != nil {
		t.Fatalf("adding the dummy: %v", err)
	}
	t.Cleanup(func() { _ = RemoveHostLink(name) })
	l, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	seed := regexp.MustCompile(` seed [0-9]+`)
	dump := func() (netlink.Netem, string) {
		q, err := rootQdisc(l)
		n, ok := q.(*netlink.Netem)
		if err != nil || !ok {
			t.Fatalf("no netem on %s: %v, %v", name, q, err)
		}
		out, err := exec.Command("tc", "qdisc", "show", "dev", name).CombinedOutput()
		if err != nil {
			t.Fatalf("tc: %v: %s", err, out)
		}
		c := *n
		c.QdiscAttrs = netlink.QdiscAttrs{Handle: n.Handle, Parent: n.Parent}
		return c, seed.ReplaceAllString(strings.TrimSpace(string(out)), "")
	}
	for _, s := range []*Shaping{
		{Delay: "20ms", Jitter: "2ms", DelayCorrelation: "25%", Limit: 500},
		{Loss: "1.5%", LossCorrelation: "10%"},
		{Delay: "5ms", Duplicate: "2%", Corrupt: "0.1%"},
		{Delay: "10ms", Reorder: "25%", ReorderCorrelation: "50%"},
		{Rate: "10mbit"},
		{Rate: "40gbit", Delay: "1ms"},
	} {
		q, err := s.BuildQdisc(l.Attrs().Index)
		if err != nil {
			t.Fatal(err)
		}
		_ = setRootShaping(l, nil)
		if err := netlink.QdiscReplace(asNetem(q)); err != nil {
			t.Fatalf("%s through the library: %v", s, err)
		}
		libNetem, libTc := dump()
		_ = setRootShaping(l, nil)
		if err := replaceQdisc(q); err != nil {
			t.Fatalf("%s as the daemon sends it: %v", s, err)
		}
		ours, oursTc := dump()
		if ours != libNetem || oursTc != libTc {
			t.Errorf("%s:\n library %+v, %q\n daemon  %+v, %q", s, libNetem, libTc, ours, oursTc)
		}
	}
}
