package wireutil_test

import (
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/emigcm98/meshnet-cni/utils/wireutil"
	"github.com/vishvananda/netlink"
)

// childQdisc returns the qdisc under the line rate of the node end name, nil when there is none.
func childQdisc(t *testing.T, name string) netlink.Qdisc {
	t.Helper()
	l, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("node end %s: %v", name, err)
	}
	qdiscs, err := netlink.QdiscList(l)
	if err != nil {
		t.Fatalf("qdiscs of %s: %v", name, err)
	}
	for _, q := range qdiscs {
		if q.Attrs().Parent == netlink.MakeHandle(2, 1) {
			return q
		}
	}
	return nil
}

// transferTime is how long n bytes take over TCP from one netns to a listener in the other.
func transferTime(t *testing.T, from, to ns.NetNS, toIP string, n int) time.Duration {
	t.Helper()
	var lis net.Listener
	in(t, to, "listening", func() error {
		var err error
		lis, err = net.Listen("tcp4", toIP+":9996")
		return err
	})
	defer lis.Close()
	done := make(chan time.Time, 1)
	go func() {
		c, err := lis.Accept()
		if err == nil {
			_, _ = io.Copy(io.Discard, c)
			c.Close()
		}
		done <- time.Now()
	}()
	var start time.Time
	in(t, from, "sending", func() error {
		c, err := net.DialTimeout("tcp4", toIP+":9996", 5*time.Second)
		if err != nil {
			return err
		}
		start = time.Now()
		_, err = c.Write(make([]byte, n))
		c.Close()
		return err
	})
	select {
	case end := <-done:
		return end.Sub(start)
	case <-time.After(30 * time.Second):
		t.Fatalf("%d bytes did not arrive in 30s", n)
		return 0
	}
}

// wantQueue checks with tc that the cable's own queue on the node end name, the bfifo under it, the tbf's
// own one included, which only tc's invisible dump shows, holds the queue LineRateSizes gives the rate.
func wantQueue(t *testing.T, name, rate string, bytesPerSec uint64) {
	t.Helper()
	if _, err := exec.LookPath("tc"); err != nil {
		t.Logf("no tc to read the queue of %s with", name)
		return
	}
	out, err := exec.Command("tc", "qdisc", "show", "dev", name, "invisible").CombinedOutput()
	if err != nil {
		t.Fatalf("tc qdisc show %s: %v: %s", name, err, out)
	}
	m := regexp.MustCompile(`bfifo \S+ parent 2:1 limit (\d+)([KM]?)b`).FindStringSubmatch(string(out))
	if m == nil {
		t.Fatalf("no bfifo under the cable of %s: %s", name, out)
	}
	got, _ := strconv.ParseFloat(m[1], 64)
	got *= map[string]float64{"": 1, "K": 1024, "M": 1024 * 1024}[m[2]]
	if _, want := wireutil.LineRateSizes(bytesPerSec, 1500); got < float64(want)-1024 || got > float64(want)+1024 {
		t.Errorf("the queue of a cable of %s on %s holds %.0f bytes, want %d", rate, name, got, want)
	}
}

// wantTree checks the root and the child of the node end name: the root's type and handle major, and
// the child's type, "" for none; "fifo" is the cable's own queue, the bfifo the tbf made, which the
// kernel leaves out of its dumps, or the one put back when a shaping went.
func wantTree(t *testing.T, name, root string, major uint16, child string) {
	t.Helper()
	r := rootQdisc(t, name)
	gotRoot, gotMajor := "", uint16(0)
	if r != nil {
		gotRoot, gotMajor = r.Type(), uint16(r.Attrs().Handle>>16)
	}
	gotChild := ""
	if c := childQdisc(t, name); c != nil {
		gotChild = c.Type()
	}
	if child == "fifo" && (gotChild == "" || gotChild == "bfifo") {
		gotChild = "fifo"
	}
	if gotRoot != root || gotMajor != major || gotChild != child {
		t.Fatalf("node end %s has root %q %d: and child %q, want %q %d: and %q", name, gotRoot, gotMajor, gotChild, root, major, child)
	}
}

// A line rate on the node end limits what goes towards its pod, under the shaping, and each of the two
// changes without the other: the cable's rate in place under a shaping that keeps its queue and
// counters, the shaping in place over the cable, and a shaping taken off leaves the cable's queue,
// never one that drops everything.
func TestLineRateTree(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	nsA, nsB := newNS(t), newNS(t)
	a := ensure(t, nsA, "a", "b", "eth1", "10.61.0.1/30", 61)
	b := ensure(t, nsB, "b", "a", "eth1", "10.61.0.2/30", 61)
	if err := wireutil.JoinHostEnds(a.Host, b.Host); err != nil {
		t.Fatalf("JoinHostEnds: %v", err)
	}
	for _, h := range []string{a.Host, b.Host} {
		if err := wireutil.SetHostEndUp(h, true); err != nil {
			t.Fatalf("SetHostEndUp(%s): %v", h, err)
		}
	}
	const n = 250_000 // a second at 2 Mbit/s
	if took := transferTime(t, nsA, nsB, "10.61.0.2", n); took > 300*time.Millisecond {
		t.Fatalf("%d bytes without a line rate took %v", n, took)
	}
	shape := func(lineRate string, s *wireutil.Shaping) {
		t.Helper()
		if err := wireutil.ShapeHostEnd(b.Host, lineRate, s, 1500); err != nil {
			t.Fatalf("ShapeHostEnd(%q, %v): %v", lineRate, s, err)
		}
	}
	delay := &wireutil.Shaping{Delay: "100ms"}

	shape("2mbit", nil)
	wantTree(t, b.Host, "tbf", 2, "fifo")
	wantQueue(t, b.Host, "2mbit", 2_000_000/8)
	if took := transferTime(t, nsA, nsB, "10.61.0.2", n); took < 800*time.Millisecond || took > 3*time.Second {
		t.Errorf("%d bytes at 2mbit took %v, want about a second", n, took)
	}
	if rootQdisc(t, a.Host) != nil {
		t.Errorf("the other direction got a line rate too")
	}
	if !wireutil.HostEndCarriesLineRate(b.Host, "2mbit") || !wireutil.HostEndShapedWith(b.Host, nil) {
		t.Errorf("the node end does not say it carries 2mbit and no shaping")
	}

	// A shaping goes over the cable, which stays as it is.
	shape("2mbit", delay)
	wantTree(t, b.Host, "tbf", 2, "netem")
	if took := connectTime(t, nsA, nsB, "10.61.0.2"); took < 100*time.Millisecond {
		t.Errorf("a connect took %v through a 100ms delay over the cable", took)
	}
	if !wireutil.HostEndShapedWith(b.Host, delay) || !wireutil.HostEndCarriesLineRate(b.Host, "2mbit") {
		t.Errorf("the node end does not say it carries 2mbit under a 100ms delay")
	}
	before := childQdisc(t, b.Host).Attrs()

	// The cable changes in place: the shaping keeps its handle and its counters.
	shape("20mbit", delay)
	wantTree(t, b.Host, "tbf", 2, "netem")
	if tbf := rootQdisc(t, b.Host).(*netlink.Tbf); tbf.Rate != 20_000_000/8 {
		t.Errorf("the cable's rate is %d bytes/s, want 20mbit", tbf.Rate)
	}
	after := childQdisc(t, b.Host).Attrs()
	if after.Handle != before.Handle || after.Statistics == nil || before.Statistics == nil || after.Statistics.Basic.Packets < before.Statistics.Basic.Packets {
		t.Errorf("the shaping under a changed cable was made again: %+v, before %+v", after, before)
	}

	// A netem that drops its rate under the cable drops it for good: it comes in fresh, under the other
	// handle, and the cable goes on.
	shape("20mbit", &wireutil.Shaping{Rate: "1mbit"})
	shape("20mbit", delay)
	if c, ok := childQdisc(t, b.Host).(*netlink.Netem); !ok || c.Rate64 != 0 {
		t.Errorf("the netem that dropped its rate under the cable is %+v", childQdisc(t, b.Host))
	}
	if took := transferTime(t, nsA, nsB, "10.61.0.2", n); took > 800*time.Millisecond {
		t.Errorf("%d bytes at 20mbit under a 100ms delay took %v, as if the dropped 1mbit stayed", n, took)
	}

	// A shaping of another kind takes the child's place; taken off, the cable's queue does.
	shape("20mbit", &wireutil.Shaping{Qdisc: "tbf", Rate: "1mbit"})
	wantTree(t, b.Host, "tbf", 2, "tbf")
	shape("20mbit", nil)
	wantTree(t, b.Host, "tbf", 2, "fifo")
	wantQueue(t, b.Host, "20mbit", 20_000_000/8)
	if took := connectTime(t, nsA, nsB, "10.61.0.2"); took > 50*time.Millisecond {
		t.Errorf("a connect took %v once the shaping went, with the cable's queue under it", took)
	}
	if took := transferTime(t, nsA, nsB, "10.61.0.2", n); took > 500*time.Millisecond {
		t.Errorf("%d bytes at 20mbit took %v", n, took)
	}
	// The queue put back follows the cable's rate as the tbf's own does.
	shape("4mbit", nil)
	wantQueue(t, b.Host, "4mbit", 4_000_000/8)
	shape("20mbit", nil)

	// The cable off a shaped end leaves the shaping at the root, as without line rates; back on, it goes
	// under it again.
	shape("20mbit", delay)
	shape("", delay)
	wantTree(t, b.Host, "netem", 1, "")
	if !wireutil.HostEndCarriesLineRate(b.Host, "") || !wireutil.HostEndShapedWith(b.Host, delay) {
		t.Errorf("the node end does not say it carries the delay alone")
	}
	shape("2mbit", delay)
	wantTree(t, b.Host, "tbf", 2, "netem")
	shape("", nil)
	wantTree(t, b.Host, "", 0, "")
	if took := transferTime(t, nsA, nsB, "10.61.0.2", n); took > 300*time.Millisecond {
		t.Errorf("%d bytes with everything off took %v", n, took)
	}
}

// An uplink carries its own line rate on its interface, under its shaping, and drops it.
func TestUplinkLineRate(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	parent := "mvtest62"
	if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: parent}}); err != nil {
		t.Fatalf("adding the dummy parent: %v", err)
	}
	t.Cleanup(func() { _ = wireutil.RemoveHostLink(parent) })
	podNs := newNS(t)
	cfg := wireutil.PodLinkConfig{LinkUID: 62, PeerPodName: "localhost", LocalIntf: "eth1", LocalIP: "192.0.2.62/24",
		LineRate: "10mbit", Shaping: &wireutil.Shaping{Delay: "5ms"}}
	if _, err := wireutil.EnsureUplink(podNs.Path(), "eth1", parent, 62, "localhost", wireutil.NewUplinkDeclared(cfg)); err != nil {
		t.Fatalf("EnsureUplink: %v", err)
	}
	kinds := func() (root, child string) {
		in(t, podNs, "reading the uplink's qdiscs", func() error {
			l, err := netlink.LinkByName("eth1")
			if err != nil {
				return err
			}
			qdiscs, err := netlink.QdiscList(l)
			for _, q := range qdiscs {
				switch q.Attrs().Parent {
				case netlink.HANDLE_ROOT:
					root = q.Type()
				case netlink.MakeHandle(2, 1):
					child = q.Type()
				}
			}
			return err
		})
		return
	}
	if root, child := kinds(); root != "tbf" || child != "netem" {
		t.Errorf("the uplink has %q over %q, want the line rate's tbf over the netem", root, child)
	}
	cfg.LineRate = ""
	if _, err := wireutil.EnsureUplink(podNs.Path(), "eth1", parent, 62, "localhost", wireutil.NewUplinkDeclared(cfg)); err != nil {
		t.Fatalf("EnsureUplink without the line rate: %v", err)
	}
	if root, child := kinds(); root != "netem" || child != "" {
		t.Errorf("the uplink without its line rate has %q over %q, want the netem alone", root, child)
	}
}
