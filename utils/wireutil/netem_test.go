package wireutil_test

import (
	"encoding/binary"
	"net"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/emigcm98/meshnet-cni/utils/wireutil"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// joined wires pods a and b of link uid on the subnet 10.<uid>.0.0/30 and joins their node ends.
func joined(t *testing.T, uid int64) (nsA, nsB ns.NetNS, a, b wireutil.PodEnd, bIP string) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	if _, err := exec.LookPath("tc"); err != nil {
		t.Skip("Test reads the qdiscs with tc")
	}
	nsA, nsB = newNS(t), newNS(t)
	subnet := "10." + strconv.FormatInt(uid, 10) + ".0."
	a = ensure(t, nsA, "a", "b", "eth1", subnet+"1/30", uid)
	b = ensure(t, nsB, "b", "a", "eth1", subnet+"2/30", uid)
	if err := wireutil.JoinHostEnds(a.Host, b.Host); err != nil {
		t.Fatalf("JoinHostEnds: %v", err)
	}
	for _, h := range []string{a.Host, b.Host} {
		if err := wireutil.SetHostEndUp(h, true); err != nil {
			t.Fatalf("SetHostEndUp(%s): %v", h, err)
		}
	}
	settle(t, nsA, nsB, subnet+"2")
	return nsA, nsB, a, b, subnet + "2"
}

// settle waits for the path from the netns from to toIP to carry everything: a node end just up drops
// what it gets until the kernel gives it its qdisc, and the neighbour takes its time after that.
func settle(t *testing.T, from, to ns.NetNS, toIP string) {
	t.Helper()
	for i := 0; i < 10; i++ {
		if len(udpProbe(t, from, to, toIP, 20, time.Millisecond, 64, 200*time.Millisecond)) == 20 {
			return
		}
	}
	t.Fatalf("the path to %s does not carry", toIP)
}

// arrival is a datagram of udpProbe that arrived: its sequence number, when it left and when it came,
// in ns of the same clock.
type arrival struct {
	seq        int
	sent, recv int64
}

// udpProbe sends n datagrams of size bytes from the netns from to toIP, one every gap, each with its
// sequence number and the time it left, and returns those that arrived within wait of the last, in the
// order they came.
func udpProbe(t *testing.T, from, to ns.NetNS, toIP string, n int, gap time.Duration, size int, wait time.Duration) []arrival {
	t.Helper()
	var conn *net.UDPConn
	in(t, to, "listening", func() error {
		var err error
		if conn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(toIP), Port: 9996}); err != nil {
			return err
		}
		// Past the node's rmem_max, as root may, so a pause of the reader loses nothing, and with the
		// kernel's time of arrival, so the reader's own delays do not count.
		raw, err := conn.SyscallConn()
		if err != nil {
			return err
		}
		var serr error
		if err := raw.Control(func(fd uintptr) {
			if serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, 16<<20); serr == nil {
				serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_TIMESTAMPNS, 1)
			}
		}); err != nil {
			return err
		}
		return serr
	})
	defer conn.Close()
	got := make(chan []arrival, 1)
	stop := make(chan time.Time, 1)
	go func() {
		var out []arrival
		buf, oob := make([]byte, 65536), make([]byte, 128)
		deadline := time.Now().Add(time.Hour)
		for {
			select {
			case d := <-stop:
				deadline = d
			default:
			}
			next := time.Now().Add(100 * time.Millisecond)
			if deadline.Before(next) {
				next = deadline
			}
			_ = conn.SetReadDeadline(next)
			k, oobn, _, _, err := conn.ReadMsgUDP(buf, oob)
			now := arrivedAt(oob[:oobn])
			if err != nil {
				if time.Now().After(deadline) {
					got <- out
					return
				}
				continue
			}
			if k >= 12 && int32(binary.BigEndian.Uint32(buf)) >= 0 {
				out = append(out, arrival{seq: int(binary.BigEndian.Uint32(buf)), sent: int64(binary.BigEndian.Uint64(buf[4:])), recv: now})
			}
		}
	}()
	in(t, from, "sending", func() error {
		c, err := net.Dial("udp4", toIP+":9996")
		if err != nil {
			return err
		}
		defer c.Close()
		msg := make([]byte, max(size, 12))
		// The first ones go while the neighbour is being resolved, and do not count.
		binary.BigEndian.PutUint32(msg, 0xffffffff)
		for i := 0; i < 5; i++ {
			_, _ = c.Write(msg)
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond)
		start := time.Now()
		for i := 0; i < n; i++ {
			next := start.Add(time.Duration(i) * gap)
			// After a pause of the sender the pace goes on from now, since the datagrams it owes, sent
			// at once, would overflow the node's backlog.
			if late := time.Since(next); late > 10*gap {
				start = start.Add(late)
				next = next.Add(late)
			}
			if gap >= 200*time.Microsecond {
				time.Sleep(time.Until(next))
			}
			for time.Now().Before(next) {
			}
			binary.BigEndian.PutUint32(msg, uint32(i))
			binary.BigEndian.PutUint64(msg[4:], uint64(time.Now().UnixNano()))
			_, _ = c.Write(msg)
		}
		return nil
	})
	stop <- time.Now().Add(wait)
	return <-got
}

// arrivedAt is the kernel's time of arrival in a datagram's control messages, or now without one.
func arrivedAt(oob []byte) int64 {
	msgs, _ := unix.ParseSocketControlMessage(oob)
	for _, m := range msgs {
		if m.Header.Level == unix.SOL_SOCKET && m.Header.Type == unix.SCM_TIMESTAMPNS && len(m.Data) >= 16 {
			return int64(binary.NativeEndian.Uint64(m.Data))*1e9 + int64(binary.NativeEndian.Uint64(m.Data[8:]))
		}
	}
	return time.Now().UnixNano()
}

// shape puts lineRate and s on the node end name, failing the test when it cannot.
func shape(t *testing.T, name, lineRate string, s *wireutil.Shaping) {
	t.Helper()
	if err := wireutil.ShapeHostEnd(name, lineRate, s, 1500); err != nil {
		t.Fatalf("ShapeHostEnd(%s, %q, %s): %v", name, lineRate, s, err)
	}
}

// netemOf returns the netem on the link name in the caller's netns, its packets sent and tc's line for
// it; nil when it has none.
func netemOf(t *testing.T, name string) (*netlink.Netem, uint32, string) {
	t.Helper()
	l, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	qdiscs, err := netlink.QdiscList(l)
	if err != nil {
		t.Fatalf("qdiscs of %s: %v", name, err)
	}
	for _, q := range qdiscs {
		if n, ok := q.(*netlink.Netem); ok {
			out, err := exec.Command("tc", "qdisc", "show", "dev", name).CombinedOutput()
			if err != nil {
				t.Fatalf("tc on %s: %v: %s", name, err, out)
			}
			var line string
			for _, l := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(l, "qdisc netem") {
					// tc 6.1 prints the jitter after two spaces.
					line = strings.Join(strings.Fields(l), " ")
				}
			}
			var sent uint32
			if st := n.Attrs().Statistics; st != nil && st.Basic != nil {
				sent = st.Basic.Packets
			}
			return n, sent, line
		}
	}
	return nil, 0, ""
}

// Every change between the three options and back to none leaves exactly what is declared, in place
// but for entering or leaving a distribution, at the root and under a line rate.
func TestNetemChanges(t *testing.T) {
	nsA, nsB, _, b, bIP := joined(t, 74)
	gemodel := &wireutil.Gemodel{P: "1%", R: "10%"}
	steps := []struct {
		s       *wireutil.Shaping
		table   bool
		inPlace bool
		has     []string
		hasNot  []string
	}{
		{&wireutil.Shaping{Delay: "10ms", Gemodel: gemodel}, false, false, []string{"delay 10ms", "loss gemodel p 1% r 10%", "1-h 100%", "1-k 0%"}, []string{"slot"}},
		{&wireutil.Shaping{Delay: "10ms", Loss: "1%"}, false, true, []string{"loss 1%"}, []string{"gemodel"}},
		{&wireutil.Shaping{Delay: "10ms", Gemodel: gemodel}, false, true, []string{"loss gemodel p 1% r 10%"}, []string{"loss 1%"}},
		{&wireutil.Shaping{Delay: "10ms"}, false, true, []string{"delay 10ms"}, []string{"loss", "gemodel"}},
		{&wireutil.Shaping{Delay: "10ms", Slot: &wireutil.Slot{MinDelay: "1ms", MaxDelay: "3ms", Packets: 5, Bytes: 6000}}, false, true, []string{"slot 1ms 3ms packets 5 bytes 6000"}, nil},
		{&wireutil.Shaping{Delay: "10ms"}, false, true, []string{"delay 10ms"}, []string{"slot"}},
		{&wireutil.Shaping{Delay: "10ms", Jitter: "2ms", Distribution: "normal"}, true, false, []string{"delay 10ms 2ms"}, nil},
		{&wireutil.Shaping{Delay: "10ms", Jitter: "2ms", Distribution: "pareto", Slot: &wireutil.Slot{MinDelay: "2ms"}}, true, true, []string{"delay 10ms 2ms", "slot 2ms 2ms"}, nil},
		{&wireutil.Shaping{Delay: "10ms", Jitter: "2ms"}, false, false, []string{"delay 10ms 2ms"}, []string{"slot"}},
	}
	for _, lineRate := range []string{"", "1gbit"} {
		var prev *netlink.Netem
		var prevSent uint32
		for i, st := range steps {
			shape(t, b.Host, lineRate, st.s)
			n, sent, line := netemOf(t, b.Host)
			if n == nil {
				t.Fatalf("line rate %q, step %d (%s): no netem", lineRate, i, st.s)
			}
			major := n.Attrs().Handle >> 16
			want := map[bool]map[bool][]uint32{false: {false: {1}, true: {3}}, true: {false: {10, 13}, true: {14, 15}}}[lineRate != ""][st.table]
			if !contains(want, major) {
				t.Errorf("line rate %q, step %d (%s): netem %d:, want one of %d", lineRate, i, st.s, major, want)
			}
			if prev != nil {
				// A netem made again counts from zero; one changed in place keeps counting.
				same := n.Attrs().Handle == prev.Attrs().Handle && sent >= prevSent
				if same != st.inPlace {
					t.Errorf("line rate %q, step %d (%s): in place %v (handle %x to %x, sent %d to %d), want %v", lineRate, i, st.s, same,
						prev.Attrs().Handle, n.Attrs().Handle, prevSent, sent, st.inPlace)
				}
			}
			for _, h := range st.has {
				if !strings.Contains(line, h) {
					t.Errorf("line rate %q, step %d (%s): tc shows %q, without %q", lineRate, i, st.s, line, h)
				}
			}
			for _, h := range st.hasNot {
				if strings.Contains(line, h) {
					t.Errorf("line rate %q, step %d (%s): tc shows %q, with %q", lineRate, i, st.s, line, h)
				}
			}
			if got := udpProbe(t, nsA, nsB, bIP, 20, time.Millisecond, 64, 300*time.Millisecond); len(got) == 0 {
				t.Errorf("line rate %q, step %d (%s): nothing crossed", lineRate, i, st.s)
			}
			prev, prevSent, _ = netemOf(t, b.Host)
		}
		shape(t, b.Host, lineRate, nil)
		if n, _, _ := netemOf(t, b.Host); n != nil {
			t.Errorf("line rate %q: a netem stays with the shaping taken off", lineRate)
		}
	}
}

func contains(list []uint32, v uint32) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// lossBursts are the loss rate of a probe of n and the mean length of its runs of lost datagrams.
func lossBursts(got []arrival, n int) (rate, burst float64) {
	seen := make([]bool, n)
	for _, a := range got {
		if a.seq < n {
			seen[a.seq] = true
		}
	}
	lost, runs := 0, 0
	for i, ok := range seen {
		if !ok {
			lost++
			if i == 0 || seen[i-1] {
				runs++
			}
		}
	}
	if runs == 0 {
		return 0, 0
	}
	return float64(lost) / float64(n), float64(lost) / float64(runs)
}

// A Gilbert-Elliott loss loses p/(p+r) of the packets, in runs of 1/r on average with 1-h at 100%, and
// with tc's defaults it is a random loss of p.
func TestNetemGemodel(t *testing.T) {
	nsA, nsB, _, b, bIP := joined(t, 75)
	const n = 30000
	if got := udpProbe(t, nsA, nsB, bIP, n, 100*time.Microsecond, 64, 500*time.Millisecond); len(got) < n*998/1000 {
		seen := map[int]bool{}
		for _, a := range got {
			seen[a.seq] = true
		}
		first, last := -1, -1
		for i := 0; i < n; i++ {
			if !seen[i] {
				if first < 0 {
					first = i
				}
				last = i
			}
		}
		t.Fatalf("the bench loses %d of %d datagrams on its own, from the %dth to the %dth", n-len(got), n, first, last)
	}
	for _, c := range []struct {
		g                    wireutil.Gemodel
		rate, burst, tolRate float64
	}{
		{wireutil.Gemodel{P: "2%", R: "20%"}, 2.0 / 22, 5, 0.02},
		{wireutil.Gemodel{P: "2%", R: "20%", OneMinusH: "50%"}, 2.0 / 22 / 2, 0, 0.015},
		{wireutil.Gemodel{P: "5%"}, 0.05, 1 / 0.95, 0.015},
	} {
		shape(t, b.Host, "", &wireutil.Shaping{Gemodel: &c.g})
		rate, burst := lossBursts(udpProbe(t, nsA, nsB, bIP, n, 100*time.Microsecond, 64, 500*time.Millisecond), n)
		t.Logf("gemodel %+v: loss %.4f in runs of %.2f, want %.4f in runs of %.2f", c.g, rate, burst, c.rate, c.burst)
		if rate < c.rate-c.tolRate || rate > c.rate+c.tolRate {
			t.Errorf("gemodel %+v lost %.4f, want about %.4f", c.g, rate, c.rate)
		}
		if c.burst > 0 && (burst < c.burst*0.8 || burst > c.burst*1.25) {
			t.Errorf("gemodel %+v lost in runs of %.2f, want about %.2f", c.g, burst, c.burst)
		}
	}
}

// Through the segmenting hop a Gilbert-Elliott loss is per packet under TCP, as a random loss is.
func TestNetemGemodelPerSegment(t *testing.T) {
	nsA, nsB, a, b, bIP := joined(t, 76)
	t.Cleanup(func() { _ = wireutil.RemoveSegmenter(b.Host) })
	s := &wireutil.Shaping{Gemodel: &wireutil.Gemodel{P: "5%"}}
	if !s.PerPacket() {
		t.Fatalf("a gemodel does not ask for the segmenting hop")
	}
	shape(t, b.Host, "", s)
	if err := wireutil.SetSegmenter(b.Host, true); err != nil {
		t.Fatalf("SetSegmenter: %v", err)
	}
	if err := wireutil.JoinHostEnds(a.Host, b.Host); err != nil {
		t.Fatalf("JoinHostEnds through the hop: %v", err)
	}
	cut := lossPerSegment(t, nsA, nsB, bIP, b.Host)
	t.Logf("a gemodel of 5%% drops %.4f per segment through the hop", cut)
	if cut < 0.03 || cut > 0.08 {
		t.Errorf("through the hop a gemodel of 5%% dropped %.4f per segment, want about 0.05", cut)
	}
}

// delays are the one-way delays of a probe in ms, less the median of an unshaped one.
func delays(got []arrival, base float64) []float64 {
	out := make([]float64, 0, len(got))
	for _, a := range got {
		out = append(out, float64(a.recv-a.sent)/1e6-base)
	}
	return out
}

func fraction(ds []float64, keep func(float64) bool) float64 {
	k := 0
	for _, d := range ds {
		if keep(d) {
			k++
		}
	}
	return float64(k) / float64(len(ds))
}

func median(ds []float64) float64 {
	s := append([]float64(nil), ds...)
	sort.Float64s(s)
	return s[len(s)/2]
}

// A jitter of 5 ms over 20 ms: uniform stays within it, normal leaves it a third of the time and falls
// below 16.25 ms a fifth, pareto never falls that low and has a tail past 30 ms; leaving a distribution
// brings the uniform back, and one distribution follows another.
func TestNetemDistributions(t *testing.T) {
	nsA, nsB, _, b, bIP := joined(t, 77)
	probe := func() []arrival {
		return udpProbe(t, nsA, nsB, bIP, 2000, 500*time.Microsecond, 64, 300*time.Millisecond)
	}
	base := median(delays(probe(), 0))
	const mu, sigma = 20.0, 5.0
	beyond := func(ds []float64) float64 {
		return fraction(ds, func(d float64) bool { return d < mu-sigma-0.5 || d > mu+sigma+0.5 })
	}
	oneSigma := func(ds []float64) float64 {
		return fraction(ds, func(d float64) bool { return d < mu-sigma || d > mu+sigma })
	}
	low := func(ds []float64) float64 { return fraction(ds, func(d float64) bool { return d < mu-0.75*sigma-0.5 }) }
	tail := func(ds []float64) float64 { return fraction(ds, func(d float64) bool { return d > mu+2*sigma }) }
	check := func(dist string) {
		shape(t, b.Host, "", &wireutil.Shaping{Delay: "20ms", Jitter: "5ms", Distribution: dist})
		ds := delays(probe(), base)
		if len(ds) < 1900 {
			t.Fatalf("distribution %q: %d of 2000 arrived", dist, len(ds))
		}
		t.Logf("distribution %q: beyond the jitter %.3f, past one sigma %.3f, under 16.25 ms %.3f, over 30 ms %.3f", dist, beyond(ds), oneSigma(ds), low(ds), tail(ds))
		switch dist {
		case "":
			if beyond(ds) > 0.01 {
				t.Errorf("uniform: %.3f beyond the jitter", beyond(ds))
			}
		case "normal":
			if oneSigma(ds) < 0.24 || oneSigma(ds) > 0.40 || low(ds) < 0.15 || low(ds) > 0.30 {
				t.Errorf("normal: %.3f past one sigma, %.3f under 16.25 ms", oneSigma(ds), low(ds))
			}
		case "pareto":
			if low(ds) > 0.01 || tail(ds) < 0.02 || tail(ds) > 0.06 {
				t.Errorf("pareto: %.3f under 16.25 ms, %.3f over 30 ms", low(ds), tail(ds))
			}
		}
	}
	for _, dist := range []string{"", "normal", "", "pareto", "normal"} {
		check(dist)
	}
}

// bursts groups arrivals by gaps under 2 ms, and returns their sizes and the gaps between them in ms.
func bursts(got []arrival) (sizes []int, gaps []float64) {
	r := make([]int64, len(got))
	for i, a := range got {
		r[i] = a.recv
	}
	sort.Slice(r, func(i, j int) bool { return r[i] < r[j] })
	for i, at := range r {
		if i == 0 || at-r[i-1] >= 2e6 {
			if i > 0 {
				gaps = append(gaps, float64(at-r[i-1])/1e6)
			}
			sizes = append(sizes, 0)
		}
		sizes[len(sizes)-1]++
	}
	return sizes, gaps
}

// Slots let packets out in bursts no closer than their minimum delay, capped by packets and by bytes,
// and the netem without them lets each go as it comes.
func TestNetemSlots(t *testing.T) {
	nsA, nsB, _, b, bIP := joined(t, 78)
	for _, c := range []struct {
		slot     wireutil.Slot
		size     int
		cap      int
		minGap   float64
		someOver float64
	}{
		{wireutil.Slot{MinDelay: "10ms", Packets: 4}, 64, 4, 9, 0},
		{wireutil.Slot{MinDelay: "10ms", Bytes: 3000}, 1000, 3, 9, 0},
		{wireutil.Slot{MinDelay: "5ms", MaxDelay: "15ms"}, 64, 0, 4.5, 10},
	} {
		shape(t, b.Host, "", &wireutil.Shaping{Slot: &c.slot})
		got := udpProbe(t, nsA, nsB, bIP, 300, time.Millisecond, c.size, 2*time.Second)
		sizes, gaps := bursts(got)
		if len(got) < 300 || len(gaps) < 10 {
			t.Fatalf("slot %+v: %d of 300 arrived in %d bursts", c.slot, len(got), len(sizes))
		}
		biggest, full := 0, 0
		for _, s := range sizes {
			biggest = max(biggest, s)
			if s == c.cap {
				full++
			}
		}
		sort.Float64s(gaps)
		t.Logf("slot %+v: %d bursts, the biggest %d, %d full; gaps from %.2f to %.2f ms", c.slot, len(sizes), biggest, full, gaps[0], gaps[len(gaps)-1])
		if c.cap > 0 && (biggest > c.cap || full < len(sizes)*3/4) {
			t.Errorf("slot %+v: bursts up to %d, %d of %d full, want %d each", c.slot, biggest, full, len(sizes), c.cap)
		}
		if gaps[0] < c.minGap {
			t.Errorf("slot %+v: two bursts %.2f ms apart, want at least %.1f", c.slot, gaps[0], c.minGap)
		}
		if c.someOver > 0 && gaps[len(gaps)-1] < c.someOver {
			t.Errorf("slot %+v: no gap over %.0f ms between its delays", c.slot, c.someOver)
		}
	}
	shape(t, b.Host, "", &wireutil.Shaping{Delay: "1ms"})
	slow := fraction(delays(udpProbe(t, nsA, nsB, bIP, 300, time.Millisecond, 64, 300*time.Millisecond), 0), func(d float64) bool { return d > 3 })
	if slow > 0.01 {
		t.Errorf("without slots %.3f of the datagrams still waited past 3 ms", slow)
	}
}

// An uplink carries the three on its own interface and leaves them as a node end does.
func TestNetemUplink(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	if _, err := exec.LookPath("tc"); err != nil {
		t.Skip("Test reads the qdiscs with tc")
	}
	parent := "mvtest79"
	if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: parent}}); err != nil {
		t.Fatalf("adding the dummy parent: %v", err)
	}
	t.Cleanup(func() { _ = wireutil.RemoveHostLink(parent) })
	podNs := newNS(t)
	for i, c := range []struct {
		lineRate string
		s        *wireutil.Shaping
		major    uint32
		has      []string
		hasNot   []string
	}{
		{"", &wireutil.Shaping{Delay: "5ms", Gemodel: &wireutil.Gemodel{P: "1%", R: "10%"}, Slot: &wireutil.Slot{MinDelay: "2ms"}}, 1, []string{"loss gemodel p 1% r 10%", "slot 2ms 2ms"}, nil},
		{"", &wireutil.Shaping{Delay: "5ms", Jitter: "1ms", Distribution: "paretonormal"}, 3, []string{"delay 5ms 1ms"}, []string{"gemodel", "slot"}},
		{"10mbit", &wireutil.Shaping{Delay: "5ms", Jitter: "1ms", Distribution: "normal", Gemodel: &wireutil.Gemodel{P: "1%"}}, 14, []string{"loss gemodel p 1%"}, nil},
		{"10mbit", &wireutil.Shaping{Delay: "5ms", Loss: "1%"}, 10, []string{"loss 1%"}, []string{"gemodel"}},
		{"", &wireutil.Shaping{Delay: "5ms"}, 1, []string{"delay 5ms"}, []string{"loss", "slot"}},
	} {
		cfg := wireutil.PodLinkConfig{LinkUID: 79, PeerPodName: "localhost", LocalIntf: "eth1", LocalIP: "192.0.2.79/24", LineRate: c.lineRate, Shaping: c.s}
		if _, err := wireutil.EnsureUplink(podNs.Path(), "eth1", parent, 79, "localhost", wireutil.NewUplinkDeclared(cfg)); err != nil {
			t.Fatalf("step %d, EnsureUplink: %v", i, err)
		}
		var n *netlink.Netem
		var line string
		in(t, podNs, "reading the uplink's netem", func() error {
			n, _, line = netemOf(t, "eth1")
			return nil
		})
		if n == nil || n.Attrs().Handle>>16 != c.major {
			t.Errorf("step %d (%s): netem %+v, want one under %d:", i, c.s, n, c.major)
			continue
		}
		for _, h := range c.has {
			if !strings.Contains(line, h) {
				t.Errorf("step %d (%s): tc shows %q, without %q", i, c.s, line, h)
			}
		}
		for _, h := range c.hasNot {
			if strings.Contains(line, h) {
				t.Errorf("step %d (%s): tc shows %q, with %q", i, c.s, line, h)
			}
		}
	}
}
