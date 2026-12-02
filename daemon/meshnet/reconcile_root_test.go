package meshnet

import (
	"context"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/containernetworking/plugins/pkg/testutils"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	fakeTopology "github.com/emigcm98/meshnet-cni/api/clientset/v1beta1/fake"
	"github.com/emigcm98/meshnet-cni/api/types/v1beta1"
	"github.com/emigcm98/meshnet-cni/utils/wireutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
)

func topologyWithLinks(name, srcIP, netNS string, links ...map[string]interface{}) *unstructured.Unstructured {
	items := make([]interface{}, len(links))
	for i, l := range links {
		items[i] = l
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "networkop.co.uk/v1beta1",
		"kind":       "Topology",
		"metadata":   map[string]interface{}{"name": name, "namespace": "default"},
		"spec":       map[string]interface{}{"links": items},
		"status":     map[string]interface{}{"src_ip": srcIP, "net_ns": netNS, "container_id": "c-" + name},
	}}
}

func toRuntimeObjects(topos []*unstructured.Unstructured) []runtime.Object {
	objs := make([]runtime.Object, len(topos))
	for i, t := range topos {
		objs[i] = t
	}
	return objs
}

func linkOf(netNS ns.NetNS, name string) netlink.Link {
	var link netlink.Link
	_ = netNS.Do(func(_ ns.NetNS) error {
		link, _ = netlink.LinkByName(name)
		return nil
	})
	return link
}

func linkKind(t *testing.T, netNS ns.NetNS, name string) string {
	t.Helper()
	if l := linkOf(netNS, name); l != nil {
		return l.Type()
	}
	return ""
}

func linkIndex(t *testing.T, netNS ns.NetNS, name string) int {
	t.Helper()
	if l := linkOf(netNS, name); l != nil {
		return l.Attrs().Index
	}
	return 0
}

func carrier(netNS ns.NetNS, name string) bool {
	if l := linkOf(netNS, name); l != nil {
		return l.Attrs().RawFlags&unix.IFF_LOWER_UP != 0
	}
	return false
}

func hasAddr(netNS ns.NetNS, name, cidr string) bool {
	found := false
	_ = netNS.Do(func(_ ns.NetNS) error {
		l, err := netlink.LinkByName(name)
		if err != nil {
			return nil
		}
		addrs, _ := netlink.AddrList(l, netlink.FAMILY_ALL)
		for _, a := range addrs {
			if a.IPNet.String() == cidr {
				found = true
			}
		}
		return nil
	})
	return found
}

// eventually polls cond for up to three seconds.
func eventually(cond func() bool) bool {
	for i := 0; i < 30; i++ {
		if cond() {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return cond()
}

// udpReaches says whether a datagram sent from the netns from to toIP arrives in the netns to.
func udpReaches(t *testing.T, from, to ns.NetNS, toIP string) bool {
	t.Helper()
	var conn *net.UDPConn
	if err := to.Do(func(_ ns.NetNS) error {
		var err error
		conn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(toIP), Port: 9999})
		return err
	}); err != nil {
		t.Fatalf("listening on %s: %v", toIP, err)
	}
	defer conn.Close()
	got := make(chan bool, 1)
	go func() {
		buf := make([]byte, 16)
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _, err := conn.ReadFromUDP(buf)
		got <- err == nil
	}()
	_ = from.Do(func(_ ns.NetNS) error {
		c, err := net.Dial("udp4", toIP+":9999")
		if err != nil {
			return err
		}
		defer c.Close()
		for i := 0; i < 10; i++ {
			_, _ = c.Write([]byte("hello"))
			time.Sleep(100 * time.Millisecond)
		}
		return nil
	})
	return <-got
}

func newNS(t *testing.T) ns.NetNS {
	t.Helper()
	n, err := testutils.NewNS()
	if err != nil {
		t.Fatalf("creating a netns: %v", err)
	}
	return n
}

// removeNS deletes a pod's netns as its sandbox going does, and waits for its links to go with it.
func removeNS(t *testing.T, n ns.NetNS, hostEnds ...string) {
	t.Helper()
	_ = n.Close()
	_ = testutils.UnmountNS(n)
	if !eventually(func() bool {
		for _, h := range hostEnds {
			if wireutil.HostLinkExists(h) {
				return false
			}
		}
		return true
	}) {
		t.Fatalf("the node ends %v outlived their netns", hostEnds)
	}
}

func newTestMeshnet(t *testing.T, topos ...*unstructured.Unstructured) *Meshnet {
	t.Helper()
	client, err := fakeTopology.NewSimpleClientset(toRuntimeObjects(topos)...)
	if err != nil {
		t.Fatalf("fake clientset: %v", err)
	}
	m := &Meshnet{nodeIP: "10.0.0.1", tClient: client, topoCache: NewTopologyCache(), defaultMTU: 1450}
	for _, topo := range topos {
		m.topoCache.Put(topo)
	}
	return m
}

func (m *Meshnet) mustReconcile(t *testing.T, topos ...*unstructured.Unstructured) {
	t.Helper()
	for _, topo := range topos {
		m.putAPI(t, topo)
		m.topoCache.Put(topo)
	}
	for _, topo := range topos {
		if err := m.ReconcilePodLinks(context.Background(), topo); err != nil {
			t.Fatalf("ReconcilePodLinks(%s): %v", topo.GetName(), err)
		}
	}
}

func dummy(t *testing.T, name string) {
	t.Helper()
	if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}); err != nil {
		t.Fatalf("adding the dummy %s: %v", name, err)
	}
	t.Cleanup(func() { _ = wireutil.RemoveHostLink(name) })
}

// Two pods of one node with a link carry frames between them, and the uplink is a macvlan on a node
// interface.
func TestReconcileSameNodeAndUplink(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	defer nsB.Close()
	dummy(t, "uplinktest0")

	a := topologyWithLinks("a", "10.0.0.1", nsA.Path(),
		map[string]interface{}{"uid": int64(7), "peer_pod": "b", "local_intf": "eth1", "peer_intf": "eth1", "local_ip": "10.7.0.1/30"},
		map[string]interface{}{"uid": int64(8), "peer_pod": "localhost", "local_intf": "eth9", "peer_intf": "uplinktest0"},
	)
	b := topologyWithLinks("b", "10.0.0.1", nsB.Path(),
		map[string]interface{}{"uid": int64(7), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth1", "local_ip": "10.7.0.2/30"},
	)
	m := newTestMeshnet(t, a, b)
	m.mustReconcile(t, a, b)

	if k := linkKind(t, nsA, "eth9"); k != "macvlan" {
		t.Fatalf("a eth9 is %q, want the macvlan of the uplink", k)
	}
	if !carrier(nsA, "eth1") || !carrier(nsB, "eth1") {
		t.Fatalf("carrier a %t, b %t after both are wired, want both", carrier(nsA, "eth1"), carrier(nsB, "eth1"))
	}
	if !udpReaches(t, nsA, nsB, "10.7.0.2") {
		t.Fatalf("a datagram from a did not reach b")
	}
}

// A pod that goes leaves its neighbour's interface in place, with its address and without carrier,
// and when it comes back in a new netns the neighbour's interface, never remade, carries again.
func TestReconcileOffAndBack(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	linkA := map[string]interface{}{"uid": int64(11), "peer_pod": "b", "local_intf": "eth1", "peer_intf": "eth1", "local_ip": "10.11.0.1/30"}
	linkB := map[string]interface{}{"uid": int64(11), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth1", "local_ip": "10.11.0.2/30"}
	a := topologyWithLinks("a", "10.0.0.1", nsA.Path(), linkA)
	b := topologyWithLinks("b", "10.0.0.1", nsB.Path(), linkB)
	m := newTestMeshnet(t, a, b)
	m.mustReconcile(t, a, b)
	kept := linkIndex(t, nsA, "eth1")

	// b goes, as its pod is deleted: its netns with it, its Topology no longer alive.
	removeNS(t, nsB, wireutil.HostEndName("default", "b", 11))
	m.mustReconcile(t, topologyWithLinks("b", "", "", linkB), a)
	if got := linkIndex(t, nsA, "eth1"); got != kept {
		t.Fatalf("a eth1 was remade or lost while b was off (ifindex %d, was %d)", got, kept)
	}
	if !hasAddr(nsA, "eth1", "10.11.0.1/30") {
		t.Errorf("a eth1 lost its address while b was off")
	}
	if carrier(nsA, "eth1") {
		t.Errorf("a eth1 keeps its carrier while b is off")
	}
	if !wireutil.PodEndAdminUp(nsA.Path(), "eth1") {
		t.Errorf("a eth1 must stay admin up while b is off, only its carrier goes")
	}

	// b comes back in a new netns.
	nsB2 := newNS(t)
	defer nsB2.Close()
	m.mustReconcile(t, topologyWithLinks("b", "10.0.0.1", nsB2.Path(), linkB), a)
	if got := linkIndex(t, nsA, "eth1"); got != kept {
		t.Fatalf("a eth1 was remade when b came back (ifindex %d, was %d)", got, kept)
	}
	if !carrier(nsA, "eth1") {
		t.Fatalf("a eth1 has no carrier with b back")
	}
	if !udpReaches(t, nsA, nsB2, "10.11.0.2") {
		t.Fatalf("a datagram from a did not reach the b that came back")
	}
}

// With the watcher running, a's carrier follows b's admin state and b's going, at once and without a
// reconcile, as on a cable.
func TestReconcileCarrierFollowsPeer(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	a := topologyWithLinks("a", "10.0.0.1", nsA.Path(),
		map[string]interface{}{"uid": int64(12), "peer_pod": "b", "local_intf": "eth1", "peer_intf": "eth1"})
	b := topologyWithLinks("b", "10.0.0.1", nsB.Path(),
		map[string]interface{}{"uid": int64(12), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth1"})
	m := newTestMeshnet(t, a, b)
	m.mustReconcile(t, a, b)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.watchHostEnds(ctx)
	time.Sleep(200 * time.Millisecond)

	setAdmin := func(n ns.NetNS, up bool) {
		_ = n.Do(func(_ ns.NetNS) error {
			l, err := netlink.LinkByName("eth1")
			if err != nil {
				return err
			}
			if up {
				return netlink.LinkSetUp(l)
			}
			return netlink.LinkSetDown(l)
		})
	}
	setAdmin(nsB, false)
	if !eventually(func() bool { return !carrier(nsA, "eth1") }) {
		t.Fatalf("a eth1 keeps its carrier after b shut its end")
	}
	setAdmin(nsB, true)
	if !eventually(func() bool { return carrier(nsA, "eth1") }) {
		t.Fatalf("a eth1 has no carrier after b brought its end back up")
	}
	removeNS(t, nsB, wireutil.HostEndName("default", "b", 12))
	if !eventually(func() bool { return !carrier(nsA, "eth1") }) {
		t.Fatalf("a eth1 keeps its carrier after b's netns went")
	}
}

// An interface deleted in a running pod queues the pod at once, on a link to another node as on one
// to a neighbour, whose node end the carrier watcher follows anyway; its pass makes it again.
func TestWatchQueuesDeletedEnds(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	dummy(t, "vteptest1")
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	defer nsB.Close()
	a := topologyWithLinks("a", "10.0.0.1", nsA.Path(),
		map[string]interface{}{"uid": int64(14), "peer_pod": "c", "local_intf": "eth4", "peer_intf": "eth1"},
		map[string]interface{}{"uid": int64(15), "peer_pod": "b", "local_intf": "eth5", "peer_intf": "eth1"})
	b := topologyWithLinks("b", "10.0.0.1", nsB.Path(),
		map[string]interface{}{"uid": int64(15), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth5"})
	c := topologyWithLinks("c", "10.0.0.2", "/var/run/netns/elsewhere",
		map[string]interface{}{"uid": int64(14), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth4"})
	m := newTestMeshnet(t, a, b, c)
	m.nodeIntf = "vteptest1"
	m.mustReconcile(t, a, b)
	m.reconcileQueue = NewReconcileQueue(0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.watchHostEnds(ctx)
	time.Sleep(200 * time.Millisecond)

	for _, intf := range []string{"eth4", "eth5"} {
		before := linkIndex(t, nsA, intf)
		if err := nsA.Do(func(_ ns.NetNS) error {
			l, err := netlink.LinkByName(intf)
			if err != nil {
				return err
			}
			return netlink.LinkDel(l)
		}); err != nil {
			t.Fatalf("deleting a %s: %v", intf, err)
		}
		select {
		case <-m.reconcileQueue.notifyChan:
		case <-time.After(5 * time.Second):
			t.Fatalf("deleting a %s queued nothing", intf)
		}
		_, keys := m.reconcileQueue.Drain()
		if !slices.Contains(keys, "default/a") {
			t.Fatalf("deleting a %s queued %v, not default/a", intf, keys)
		}
		m.mustReconcile(t, a)
		if after := linkIndex(t, nsA, intf); after == before {
			t.Fatalf("a %s is not a new interface after its pass (ifindex %d)", intf, after)
		}
	}
}

// Each time an end is made again in a running pod its row counts it, the end the pod started with has
// no count, a pass that makes nothing leaves the count, and a link given another interface under its
// uid starts a row of its own.
func TestReconcileRemakes(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	dummy(t, "uplinktest2")
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	defer nsB.Close()
	linkAB := map[string]interface{}{"uid": int64(17), "peer_pod": "b", "local_intf": "eth1", "peer_intf": "eth1"}
	uplink := map[string]interface{}{"uid": int64(18), "peer_pod": "localhost", "local_intf": "eth8", "peer_intf": "uplinktest2"}
	a := topologyWithLinks("a", "10.0.0.1", nsA.Path(), linkAB, uplink)
	b := topologyWithLinks("b", "10.0.0.1", nsB.Path(),
		map[string]interface{}{"uid": int64(17), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth1"})
	m := newTestMeshnet(t, a, b)
	m.mustReconcile(t, a, b)
	del := func(intf string) {
		t.Helper()
		if err := nsA.Do(func(_ ns.NetNS) error {
			l, err := netlink.LinkByName(intf)
			if err != nil {
				return err
			}
			return netlink.LinkDel(l)
		}); err != nil {
			t.Fatalf("deleting a %s: %v", intf, err)
		}
	}
	want := func(when string, link, intf string, uid, n int) {
		t.Helper()
		s := m.statusLinks(t, "a")[uid]
		if s.LocalIntf != intf || s.Remakes != n || s.IfIndex != linkIndex(t, nsA, intf) {
			t.Fatalf("%s: a's %s row %+v, want %s with %d remakes and the pod's ifindex %d", when, link, s, intf, n, linkIndex(t, nsA, intf))
		}
	}
	want("born", "veth", "eth1", 17, 0)
	want("born", "uplink", "eth8", 18, 0)
	del("eth1")
	del("eth8")
	m.mustReconcile(t, a)
	want("made again", "veth", "eth1", 17, 1)
	want("made again", "uplink", "eth8", 18, 1)
	m.mustReconcile(t, a)
	want("a pass that made nothing", "veth", "eth1", 17, 1)
	del("eth1")
	m.mustReconcile(t, a)
	want("made again once more", "veth", "eth1", 17, 2)
	linkAB["local_intf"] = "eth2"
	m.mustReconcile(t, topologyWithLinks("a", "10.0.0.1", nsA.Path(), linkAB, uplink))
	want("another interface under the uid", "veth", "eth2", 17, 0)
}

// An uplink deleted in its pod, which has no node end, queues the pod within a poll of the uplink
// watcher, and one the last pass did not wire is not looked for.
func TestWatchQueuesDeletedUplink(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	dummy(t, "uplinktest1")
	nsA := newNS(t)
	defer nsA.Close()
	a := topologyWithLinks("a", "10.0.0.1", nsA.Path(),
		map[string]interface{}{"uid": int64(16), "peer_pod": "localhost", "local_intf": "eth6", "peer_intf": "uplinktest1"})
	m := newTestMeshnet(t, a)
	m.mustReconcile(t, a)
	m.reconcileQueue = NewReconcileQueue(0)
	defer func(p time.Duration) { uplinkPoll = p }(uplinkPoll)
	uplinkPoll = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.watchUplinks(ctx)

	before := linkIndex(t, nsA, "eth6")
	if err := nsA.Do(func(_ ns.NetNS) error {
		l, err := netlink.LinkByName("eth6")
		if err != nil {
			return err
		}
		return netlink.LinkDel(l)
	}); err != nil {
		t.Fatalf("deleting a eth6: %v", err)
	}
	select {
	case <-m.reconcileQueue.notifyChan:
	case <-time.After(3 * time.Second):
		t.Fatalf("deleting the uplink a eth6 queued nothing")
	}
	if _, keys := m.reconcileQueue.Drain(); !slices.Contains(keys, "default/a") {
		t.Fatalf("deleting the uplink a eth6 queued %v, not default/a", keys)
	}
	m.mustReconcile(t, a)
	if after := linkIndex(t, nsA, "eth6"); after == 0 || after == before {
		t.Fatalf("a eth6 is not a new uplink after its pass (ifindex %d, was %d)", after, before)
	}

	// An uplink whose parent is gone fails its pass and is left to the pass's retries, not polled.
	m.setUplinks("default/a", "", nil)
	bad := topologyWithLinks("a", "10.0.0.1", nsA.Path(),
		map[string]interface{}{"uid": int64(16), "peer_pod": "localhost", "local_intf": "eth7", "peer_intf": "nosuchparent"})
	m.putAPI(t, bad)
	_ = m.ReconcilePodLinks(context.Background(), bad)
	m.joinsMu.Lock()
	u := m.uplinks["default/a"]
	m.joinsMu.Unlock()
	if slices.Contains(u.intfs, "eth7") {
		t.Fatalf("an uplink that failed is polled: %+v", u)
	}
}

// A link whose peer moves from another node onto this one changes transport on the node side only:
// the pod's interface is the same one before and after, and the vxlan goes.
func TestReconcileTransportChangeKeepsInterface(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	dummy(t, "vteptest0")
	nsA := newNS(t)
	defer nsA.Close()
	linkA := map[string]interface{}{"uid": int64(13), "peer_pod": "c", "local_intf": "eth3", "peer_intf": "eth1", "local_ip": "10.13.0.1/30"}
	linkC := map[string]interface{}{"uid": int64(13), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth3", "local_ip": "10.13.0.3/30"}
	a := topologyWithLinks("a", "10.0.0.1", nsA.Path(), linkA)
	c := topologyWithLinks("c", "10.0.0.2", "/var/run/netns/elsewhere", linkC)
	m := newTestMeshnet(t, a, c)
	m.nodeIntf = "vteptest0"
	m.mustReconcile(t, a)

	vx := wireutil.HostVxlanName("default", "a", 13)
	l, err := netlink.LinkByName(vx)
	if err != nil {
		t.Fatalf("no vxlan %s towards c's node: %v", vx, err)
	}
	if v, ok := l.(*netlink.Vxlan); !ok || v.VxlanId != 13+vxlanBase || !v.Group.Equal(net.ParseIP("10.0.0.2")) {
		t.Fatalf("%s is not the vxlan to c's node with VNI %d: %+v", vx, 13+vxlanBase, l)
	}
	if !carrier(nsA, "eth3") {
		t.Fatalf("a eth3 has no carrier with c up on another node")
	}
	kept := linkIndex(t, nsA, "eth3")

	nsC := newNS(t)
	defer nsC.Close()
	m.mustReconcile(t, topologyWithLinks("c", "10.0.0.1", nsC.Path(), linkC), a)
	if wireutil.HostLinkExists(vx) {
		t.Errorf("the vxlan %s outlived the move onto this node", vx)
	}
	if got := linkIndex(t, nsA, "eth3"); got != kept {
		t.Fatalf("a eth3 was remade by c's move (ifindex %d, was %d)", got, kept)
	}
	if !udpReaches(t, nsA, nsC, "10.13.0.3") {
		t.Fatalf("a datagram from a did not reach c on this node")
	}
}

// Links removed from the spec go from the running pods, with their node ends and vxlans, while the
// link that stays is not touched and an interface of the workload's own is left alone.
func TestReconcilePrunesRemovedLinks(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	dummy(t, "vteptest1")
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	defer nsB.Close()
	if err := nsA.Do(func(_ ns.NetNS) error {
		return netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "eth5"}})
	}); err != nil {
		t.Fatalf("adding the workload's own interface: %v", err)
	}

	keepAB := map[string]interface{}{"uid": int64(21), "peer_pod": "b", "local_intf": "eth1", "peer_intf": "eth1"}
	dropAB := map[string]interface{}{"uid": int64(22), "peer_pod": "b", "local_intf": "eth2", "peer_intf": "eth2"}
	dropAC := map[string]interface{}{"uid": int64(23), "peer_pod": "c", "local_intf": "eth3", "peer_intf": "eth1"}
	keepBA := map[string]interface{}{"uid": int64(21), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth1"}
	dropBA := map[string]interface{}{"uid": int64(22), "peer_pod": "a", "local_intf": "eth2", "peer_intf": "eth2"}
	a := topologyWithLinks("a", "10.0.0.1", nsA.Path(), keepAB, dropAB, dropAC)
	b := topologyWithLinks("b", "10.0.0.1", nsB.Path(), keepBA, dropBA)
	c := topologyWithLinks("c", "10.0.0.2", "/var/run/netns/elsewhere",
		map[string]interface{}{"uid": int64(23), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth3"})
	m := newTestMeshnet(t, a, b, c)
	m.nodeIntf = "vteptest1"
	m.mustReconcile(t, a, b)
	vx := wireutil.HostVxlanName("default", "a", 23)
	for _, name := range []string{"eth1", "eth2", "eth3"} {
		if k := linkKind(t, nsA, name); k != "veth" {
			t.Fatalf("a %s is %q after the first pass, want veth", name, k)
		}
	}
	if !wireutil.HostLinkExists(vx) {
		t.Fatalf("no vxlan %s for the link to c", vx)
	}
	keptIndex := linkIndex(t, nsA, "eth1")

	m.mustReconcile(t, topologyWithLinks("a", "10.0.0.1", nsA.Path(), keepAB), topologyWithLinks("b", "10.0.0.1", nsB.Path(), keepBA))
	for _, name := range []string{"eth2", "eth3"} {
		if k := linkKind(t, nsA, name); k != "" {
			t.Errorf("a still has %s (%s) after its link left the spec", name, k)
		}
	}
	if k := linkKind(t, nsB, "eth2"); k != "" {
		t.Errorf("b still has eth2 (%s) after its link left the spec", k)
	}
	if wireutil.HostLinkExists(vx) {
		t.Errorf("the vxlan %s outlived its link", vx)
	}
	if got := linkIndex(t, nsA, "eth1"); got != keptIndex {
		t.Errorf("a eth1 was remade (ifindex %d, was %d), the link that stays must not be touched", got, keptIndex)
	}
	if k := linkKind(t, nsA, "eth5"); k != "dummy" {
		t.Errorf("the workload's own eth5 is %q, it must be left alone", k)
	}
}

// SetAlive on a pod queues it, when it runs here, and the local pods linked to it.
func TestEnqueuePodAndDependents(t *testing.T) {
	m := &Meshnet{nodeIP: "10.0.0.1", topoCache: NewTopologyCache(), reconcileQueue: NewReconcileQueue(0)}
	m.topoCache.Put(createFakePodTopology("here", "default", "10.0.0.1", "/proc/1/ns/net", []string{"moved"}))
	m.topoCache.Put(createFakePodTopology("elsewhere", "default", "10.0.0.2", "/proc/1/ns/net", []string{"moved"}))
	m.topoCache.Put(createFakePodTopology("moved", "default", "10.0.0.1", "/proc/1/ns/net", []string{"here", "elsewhere"}))

	m.enqueuePodAndDependents("default", "moved")
	<-m.reconcileQueue.notifyChan
	_, keys := m.reconcileQueue.Drain()
	got := map[string]bool{}
	for _, k := range keys {
		got[k] = true
	}
	if len(got) != 2 || !got["default/moved"] || !got["default/here"] {
		t.Fatalf("queued %v, want default/moved and default/here (default/elsewhere runs on another node)", keys)
	}
}

// An unplugged link is a pulled cable: both pods keep their interfaces administratively up and see
// no carrier, on one node and across nodes, and plugging it back brings the carrier and the frames.
// Either end declaring it unplugs the link.
func TestReconcileUnplugged(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	dummy(t, "vteptest1")
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	defer nsB.Close()
	linkAB := map[string]interface{}{"uid": int64(21), "peer_pod": "b", "local_intf": "eth1", "peer_intf": "eth1", "local_ip": "10.21.0.1/30"}
	linkBA := map[string]interface{}{"uid": int64(21), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth1", "local_ip": "10.21.0.2/30"}
	linkAC := map[string]interface{}{"uid": int64(22), "peer_pod": "c", "local_intf": "eth2", "peer_intf": "eth1", "local_ip": "10.22.0.1/30"}
	linkCA := map[string]interface{}{"uid": int64(22), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth2", "local_ip": "10.22.0.3/30"}
	with := func(l map[string]interface{}, unplugged bool) map[string]interface{} {
		out := make(map[string]interface{}, len(l)+1)
		for k, v := range l {
			out[k] = v
		}
		if unplugged {
			out["unplugged"] = true
		}
		return out
	}
	c := topologyWithLinks("c", "10.0.0.2", "/var/run/netns/elsewhere", linkCA)
	topos := func(unplugAB, unplugAC bool) []*unstructured.Unstructured {
		return []*unstructured.Unstructured{
			topologyWithLinks("a", "10.0.0.1", nsA.Path(), linkAB, with(linkAC, unplugAC)),
			// The link to b is unplugged from b's side only: either end pulls the cable.
			topologyWithLinks("b", "10.0.0.1", nsB.Path(), with(linkBA, unplugAB)),
		}
	}
	m := newTestMeshnet(t, append(topos(false, false), c)...)
	m.nodeIntf = "vteptest1"
	m.mustReconcile(t, topos(false, false)...)
	if !carrier(nsA, "eth1") || !carrier(nsB, "eth1") || !carrier(nsA, "eth2") {
		t.Fatalf("plugged links have no carrier")
	}
	kept := linkIndex(t, nsA, "eth1")

	m.mustReconcile(t, topos(true, true)...)
	for _, end := range []struct {
		n    ns.NetNS
		intf string
	}{{nsA, "eth1"}, {nsB, "eth1"}, {nsA, "eth2"}} {
		if carrier(end.n, end.intf) {
			t.Errorf("%s keeps its carrier with the cable unplugged", end.intf)
		}
		if !wireutil.PodEndAdminUp(end.n.Path(), end.intf) {
			t.Errorf("%s must stay admin up with the cable unplugged", end.intf)
		}
	}
	// The carrier watcher's own pass must not plug it back.
	m.syncCarrier(wireutil.HostEndName("default", "a", 21))
	if carrier(nsA, "eth1") || carrier(nsB, "eth1") {
		t.Errorf("syncCarrier plugged an unplugged link back")
	}

	m.mustReconcile(t, topos(false, false)...)
	if got := linkIndex(t, nsA, "eth1"); got != kept {
		t.Fatalf("a eth1 was remade by plugging the cable back (ifindex %d, was %d)", got, kept)
	}
	if !carrier(nsA, "eth1") || !carrier(nsB, "eth1") || !carrier(nsA, "eth2") {
		t.Fatalf("plugged back, the links have no carrier")
	}
	if !udpReaches(t, nsA, nsB, "10.21.0.2") {
		t.Fatalf("a datagram from a did not reach b after plugging the cable back")
	}
}

// The declaration of a link reaches a running pod: a new MAC and a new address list are applied
// by the next reconcile, and what the workload changed of the rest stays.
func TestReconcileDeclaredLive(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	defer nsB.Close()
	linkA := map[string]interface{}{"uid": int64(23), "peer_pod": "b", "local_intf": "eth1", "peer_intf": "eth1", "local_ip": "10.23.0.1/30",
		"addresses": []interface{}{"fd23::1/64"}, "mac": "02:23:00:00:00:01", "mtu": int64(1400)}
	linkB := map[string]interface{}{"uid": int64(23), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth1", "local_ip": "10.23.0.2/30"}
	a := topologyWithLinks("a", "10.0.0.1", nsA.Path(), linkA)
	b := topologyWithLinks("b", "10.0.0.1", nsB.Path(), linkB)
	m := newTestMeshnet(t, a, b)
	m.mustReconcile(t, a, b)
	l := linkOf(nsA, "eth1")
	if l == nil || l.Attrs().HardwareAddr.String() != "02:23:00:00:00:01" || l.Attrs().MTU != 1400 || !hasAddr(nsA, "eth1", "fd23::1/64") {
		t.Fatalf("a eth1 was not born as declared: %+v", l)
	}
	if lb := linkOf(nsB, "eth1"); lb == nil || lb.Attrs().MTU != 1400 {
		t.Fatalf("b eth1 does not have the MTU a declared for the link")
	}

	// The workload lowers a's MTU by hand.
	if err := nsA.Do(func(_ ns.NetNS) error { return netlink.LinkSetMTU(linkOf(nsA, "eth1"), 1300) }); err != nil {
		t.Fatalf("lowering the MTU: %v", err)
	}
	linkA2 := map[string]interface{}{"uid": int64(23), "peer_pod": "b", "local_intf": "eth1", "peer_intf": "eth1", "local_ip": "10.23.0.1/30",
		"addresses": []interface{}{"fd23::5/64"}, "mac": "02:23:00:00:00:05", "mtu": int64(1400)}
	m.mustReconcile(t, topologyWithLinks("a", "10.0.0.1", nsA.Path(), linkA2), b)
	l = linkOf(nsA, "eth1")
	if l.Attrs().HardwareAddr.String() != "02:23:00:00:00:05" || hasAddr(nsA, "eth1", "fd23::1/64") || !hasAddr(nsA, "eth1", "fd23::5/64") {
		t.Errorf("a eth1 did not take its new MAC and addresses: mac %s, fd23::1 %t, fd23::5 %t",
			l.Attrs().HardwareAddr, hasAddr(nsA, "eth1", "fd23::1/64"), hasAddr(nsA, "eth1", "fd23::5/64"))
	}
	if l.Attrs().MTU != 1300 {
		t.Errorf("a eth1 MTU %d: the workload's 1300 must stay while the declared MTU does not change", l.Attrs().MTU)
	}
}

// rootQdiscType is the kind of the root qdisc of the node end name, empty for the veth's default.
func rootQdiscType(t *testing.T, name string) string {
	t.Helper()
	l, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("node end %s: %v", name, err)
	}
	qdiscs, _ := netlink.QdiscList(l)
	for _, q := range qdiscs {
		if q.Attrs().Parent == netlink.HANDLE_ROOT && q.Type() != "noqueue" {
			return q.Type()
		}
	}
	return ""
}

// What an end declares it sends is shaped on the node end of the other side, on one node and across
// nodes, follows the declaration, and an invalid one is reported without keeping the link unwired.
// redirectTarget is the name of the link the ingress of the node link name redirects into.
func redirectTarget(t *testing.T, name string) string {
	t.Helper()
	l, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	filters, err := netlink.FilterList(l, netlink.HANDLE_MIN_INGRESS)
	if err != nil || len(filters) != 1 {
		return ""
	}
	m, ok := filters[0].(*netlink.MatchAll)
	if !ok || len(m.Actions) != 1 {
		return ""
	}
	a, ok := m.Actions[0].(*netlink.MirredAction)
	if !ok {
		return ""
	}
	target, err := netlink.LinkByIndex(a.Ifindex)
	if err != nil {
		return ""
	}
	return target.Attrs().Name
}

func TestReconcileShaping(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	dummy(t, "vteptest2")
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	defer nsB.Close()
	link := func(uid int64, peer, local, peerIntf, ip string, shaping map[string]interface{}) map[string]interface{} {
		l := map[string]interface{}{"uid": uid, "peer_pod": peer, "local_intf": local, "peer_intf": peerIntf, "local_ip": ip}
		if shaping != nil {
			l["shaping"] = shaping
		}
		return l
	}
	c := topologyWithLinks("c", "10.0.0.2", "/var/run/netns/elsewhere",
		link(25, "a", "eth1", "eth2", "10.25.0.3/30", map[string]interface{}{"loss": "5%"}))
	topos := func(bShaping map[string]interface{}) []*unstructured.Unstructured {
		return []*unstructured.Unstructured{
			topologyWithLinks("a", "10.0.0.1", nsA.Path(), link(24, "b", "eth1", "eth1", "10.24.0.1/30", nil), link(25, "c", "eth2", "eth1", "10.25.0.1/30", nil)),
			topologyWithLinks("b", "10.0.0.1", nsB.Path(), link(24, "a", "eth1", "eth1", "10.24.0.2/30", bShaping)),
		}
	}
	m := newTestMeshnet(t, append(topos(map[string]interface{}{"delay": "20ms"}), c)...)
	m.nodeIntf = "vteptest2"
	m.mustReconcile(t, topos(map[string]interface{}{"delay": "20ms"})...)
	hostA24, hostB24 := wireutil.HostEndName("default", "a", 24), wireutil.HostEndName("default", "b", 24)
	hostA25 := wireutil.HostEndName("default", "a", 25)
	t.Cleanup(func() {
		_ = wireutil.RemoveSegmenter(hostA24)
		_ = wireutil.RemoveSegmenter(hostA25)
	})
	if got := rootQdiscType(t, hostA24); got != "netem" {
		t.Errorf("what b sends towards a is not shaped on a's node end: %q", got)
	}
	if got := rootQdiscType(t, hostB24); got != "" {
		t.Errorf("b's node end got %q, but a declares nothing for what it sends", got)
	}
	if got := rootQdiscType(t, hostA25); got != "netem" {
		t.Errorf("what c sends from another node is not shaped on a's node end: %q", got)
	}
	// The status of the receiving end says what it carries, as the peer declared it.
	m.wantPeerShaping(t, "a", 24, &v1beta1.Shaping{Delay: "20ms"})
	m.wantPeerShaping(t, "a", 25, &v1beta1.Shaping{Loss: "5%"})
	m.wantPeerShaping(t, "b", 24, nil)

	// Loss from c, across nodes, goes through the segmenting hop of a's node end; a delay needs none.
	vxA25 := wireutil.HostVxlanName("default", "a", 25)
	if !wireutil.HostLinkExists(wireutil.SegmenterName(hostA25)) || redirectTarget(t, vxA25) != wireutil.SegmenterName(hostA25) {
		t.Errorf("loss across nodes: %s redirects into %q, want the segmenting hop of %s", vxA25, redirectTarget(t, vxA25), hostA25)
	}
	if wireutil.HostLinkExists(wireutil.SegmenterName(hostA24)) {
		t.Errorf("a delay got a segmenting hop on %s", hostA24)
	}
	// Loss from b, on one node, gets one too, and the link carries through it; it goes with the loss.
	m.mustReconcile(t, topos(map[string]interface{}{"loss": "1%"})...)
	if got := redirectTarget(t, hostB24); got != wireutil.SegmenterName(hostA24) {
		t.Errorf("loss on one node: %s redirects into %q, want the segmenting hop of %s", hostB24, got, hostA24)
	}
	if !udpReaches(t, nsB, nsA, "10.24.0.1") {
		t.Errorf("b does not reach a through the segmenting hop")
	}
	m.mustReconcile(t, topos(map[string]interface{}{"qdisc": "tbf", "rate": "1mbit"})...)
	if wireutil.HostLinkExists(wireutil.SegmenterName(hostA24)) || redirectTarget(t, hostB24) != hostA24 {
		t.Errorf("without loss: the hop of %s is still there or %s redirects into %q", hostA24, hostB24, redirectTarget(t, hostB24))
	}
	if !udpReaches(t, nsB, nsA, "10.24.0.1") {
		t.Errorf("b does not reach a once the segmenting hop is gone")
	}
	if got := rootQdiscType(t, hostA24); got != "tbf" {
		t.Errorf("b's new shaping did not reach a's node end: %q", got)
	}
	m.wantPeerShaping(t, "a", 24, &v1beta1.Shaping{Qdisc: "tbf", Rate: "1mbit"})
	m.mustReconcile(t, topos(nil)...)
	if got := rootQdiscType(t, hostA24); got != "" {
		t.Errorf("a's node end keeps %q after b dropped its shaping", got)
	}
	m.wantPeerShaping(t, "a", 24, nil)

	// An invalid shaping is in the pod's plumbing error, and the link is wired all the same; the node
	// end keeps the last valid one, and so does the status, which says why in the link's error.
	m.mustReconcile(t, topos(map[string]interface{}{"delay": "20ms", "limit": int64(500)})...)
	bad := topos(map[string]interface{}{"jitter": "5ms"})
	m.topoCache.Put(bad[1])
	m.putAPI(t, bad[1])
	err := m.ReconcilePodLinks(context.Background(), m.apiTopology(t, "a"))
	if err == nil || !strings.Contains(err.Error(), "a jitter needs a delay") {
		t.Errorf("an invalid shaping reconciled with %v, want its error", err)
	}
	if !carrier(nsA, "eth1") || !carrier(nsA, "eth2") {
		t.Errorf("an invalid shaping kept the links of a from being wired")
	}
	m.wantPeerShaping(t, "a", 24, &v1beta1.Shaping{Delay: "20ms", Limit: 500})
	if s := m.statusLinks(t, "a")[24]; !strings.Contains(s.Error, "shaping from b") {
		t.Errorf("link 24 of a, with b's shaping invalid: error %q", s.Error)
	}
}

// lineRateOn reads the line rate on the node end name: the rate of its cable in bytes per second and the
// kind of the qdisc under it, 0 and "" without a cable.
func lineRateOn(t *testing.T, name string) (uint64, string) {
	t.Helper()
	l, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("node end %s: %v", name, err)
	}
	qdiscs, err := netlink.QdiscList(l)
	if err != nil {
		t.Fatalf("qdiscs of %s: %v", name, err)
	}
	var rate uint64
	child := ""
	for _, q := range qdiscs {
		if tbf, ok := q.(*netlink.Tbf); ok && q.Attrs().Parent == netlink.HANDLE_ROOT && q.Attrs().Handle == netlink.MakeHandle(2, 0) {
			rate = tbf.Rate
		}
		if q.Attrs().Parent == netlink.MakeHandle(2, 1) {
			child = q.Type()
		}
	}
	return rate, child
}

// wantPeerLineRate checks the peer_line_rate of link uid in the status of name.
func (m *Meshnet) wantPeerLineRate(t *testing.T, name string, uid int, want string) {
	t.Helper()
	if got := m.statusLinks(t, name)[uid].PeerLineRate; got != want {
		t.Errorf("peer_line_rate of link %d in %s: %q, want %q", uid, name, got, want)
	}
}

// The line rate a peer declares lands under its shaping on the node end of the other side, on one node
// and across nodes, each of the two on its own: the status says which the node end carries, the shaping
// changes over the cable, loss still goes through the segmenting hop, and an invalid declaration of one
// keeps its last valid one while the other changes.
func TestReconcileLineRate(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	dummy(t, "vteptest4")
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	defer nsB.Close()
	link := func(uid int64, peer, local, peerIntf, ip string, extra map[string]interface{}) map[string]interface{} {
		l := map[string]interface{}{"uid": uid, "peer_pod": peer, "local_intf": local, "peer_intf": peerIntf, "local_ip": ip}
		for k, v := range extra {
			l[k] = v
		}
		return l
	}
	c := topologyWithLinks("c", "10.0.0.2", "/var/run/netns/elsewhere",
		link(48, "a", "eth1", "eth2", "10.48.0.3/30", map[string]interface{}{"line_rate": "10mbit"}))
	topos := func(b map[string]interface{}) []*unstructured.Unstructured {
		return []*unstructured.Unstructured{
			topologyWithLinks("a", "10.0.0.1", nsA.Path(), link(47, "b", "eth1", "eth1", "10.47.0.1/30", nil), link(48, "c", "eth2", "eth1", "10.48.0.1/30", nil)),
			topologyWithLinks("b", "10.0.0.1", nsB.Path(), link(47, "a", "eth1", "eth1", "10.47.0.2/30", b)),
		}
	}
	cable := map[string]interface{}{"line_rate": "100mbit"}
	m := newTestMeshnet(t, append(topos(cable), c)...)
	m.nodeIntf = "vteptest4"
	m.mustReconcile(t, topos(cable)...)
	hostA47, hostB47 := wireutil.HostEndName("default", "a", 47), wireutil.HostEndName("default", "b", 47)
	hostA48 := wireutil.HostEndName("default", "a", 48)
	t.Cleanup(func() { _ = wireutil.RemoveSegmenter(hostA47) })
	if rate, child := lineRateOn(t, hostA47); rate != 100_000_000/8 || child != "" {
		t.Errorf("what b sends towards a: a cable of %d bytes/s over %q, want 100mbit over its own queue", rate, child)
	}
	if rate, _ := lineRateOn(t, hostA48); rate != 10_000_000/8 {
		t.Errorf("what c sends from another node: a cable of %d bytes/s, want 10mbit", rate)
	}
	if got := rootQdiscType(t, hostB47); got != "" {
		t.Errorf("b's node end got %q, but a declares nothing for what it sends", got)
	}
	m.wantPeerLineRate(t, "a", 47, "100mbit")
	m.wantPeerLineRate(t, "a", 48, "10mbit")
	m.wantPeerLineRate(t, "b", 47, "")

	// A shaping goes over the cable and the status says both; loss goes through the segmenting hop.
	m.mustReconcile(t, topos(map[string]interface{}{"line_rate": "100mbit", "shaping": map[string]interface{}{"loss": "1%"}})...)
	if rate, child := lineRateOn(t, hostA47); rate != 100_000_000/8 || child != "netem" {
		t.Errorf("a loss over the cable: %d bytes/s over %q, want 100mbit over a netem", rate, child)
	}
	if got := redirectTarget(t, hostB47); got != wireutil.SegmenterName(hostA47) {
		t.Errorf("loss over a cable: %s redirects into %q, want the segmenting hop of %s", hostB47, got, hostA47)
	}
	if !udpReaches(t, nsB, nsA, "10.47.0.1") {
		t.Errorf("b does not reach a through the hop and the cable")
	}
	m.wantPeerShaping(t, "a", 47, &v1beta1.Shaping{Loss: "1%"})
	m.wantPeerLineRate(t, "a", 47, "100mbit")

	// An invalid line rate keeps the last valid one and says why, and the shaping changes all the same.
	bad := topos(map[string]interface{}{"line_rate": "1bit", "shaping": map[string]interface{}{"delay": "30ms"}})
	m.topoCache.Put(bad[1])
	m.putAPI(t, bad[1])
	err := m.ReconcilePodLinks(context.Background(), m.apiTopology(t, "a"))
	if err == nil || !strings.Contains(err.Error(), "line rate") {
		t.Errorf("an invalid line rate reconciled with %v, want its error", err)
	}
	if rate, child := lineRateOn(t, hostA47); rate != 100_000_000/8 || child != "netem" {
		t.Errorf("an invalid line rate left %d bytes/s over %q, want the last valid 100mbit under the new netem", rate, child)
	}
	m.wantPeerLineRate(t, "a", 47, "100mbit")
	m.wantPeerShaping(t, "a", 47, &v1beta1.Shaping{Delay: "30ms"})
	if s := m.statusLinks(t, "a")[47]; !strings.Contains(s.Error, "line rate from b") {
		t.Errorf("link 47 of a, with b's line rate invalid: error %q", s.Error)
	}

	// An invalid shaping keeps its last valid one, and the line rate changes all the same.
	bad = topos(map[string]interface{}{"line_rate": "10mbit", "shaping": map[string]interface{}{"jitter": "5ms"}})
	m.topoCache.Put(bad[1])
	m.putAPI(t, bad[1])
	if err := m.ReconcilePodLinks(context.Background(), m.apiTopology(t, "a")); err == nil || !strings.Contains(err.Error(), "a jitter needs a delay") {
		t.Errorf("an invalid shaping reconciled with %v, want its error", err)
	}
	if rate, child := lineRateOn(t, hostA47); rate != 10_000_000/8 || child != "netem" {
		t.Errorf("an invalid shaping left %d bytes/s over %q, want 10mbit under the last valid netem", rate, child)
	}
	m.wantPeerLineRate(t, "a", 47, "10mbit")
	m.wantPeerShaping(t, "a", 47, &v1beta1.Shaping{Delay: "30ms"})

	// The cable off leaves the shaping at the root, as without line rates; both off, nothing.
	m.mustReconcile(t, topos(map[string]interface{}{"shaping": map[string]interface{}{"delay": "30ms"}})...)
	if rate, _ := lineRateOn(t, hostA47); rate != 0 || rootQdiscType(t, hostA47) != "netem" {
		t.Errorf("the cable off: %d bytes/s, root %q, want the netem alone", rate, rootQdiscType(t, hostA47))
	}
	m.wantPeerLineRate(t, "a", 47, "")
	m.mustReconcile(t, topos(nil)...)
	if got := rootQdiscType(t, hostA47); got != "" {
		t.Errorf("a's node end keeps %q with nothing declared", got)
	}
	m.wantPeerShaping(t, "a", 47, nil)
}

// After a failure the status keeps what the node end still carries, and nothing when it is gone.
func TestLastCarried(t *testing.T) {
	if got := lastShaping("mn-none", &v1beta1.Shaping{Delay: "5ms"}); got != nil {
		t.Errorf("a node end that is not there kept the shaping %+v", got)
	}
	if got := lastShaping("mn-none", nil); got != nil {
		t.Errorf("no shaping before: %+v, want none", got)
	}
	if got := lastLineRate("mn-none", "10mbit"); got != "" {
		t.Errorf("a node end that is not there kept the line rate %q", got)
	}
}

// wantPeerShaping checks the peer_shaping of link uid in the status of name.
func (m *Meshnet) wantPeerShaping(t *testing.T, name string, uid int, want *v1beta1.Shaping) {
	t.Helper()
	got := m.statusLinks(t, name)[uid].PeerShaping
	if (got == nil) != (want == nil) || (got != nil && *got != *want) {
		t.Errorf("peer_shaping of link %d in %s: %+v, want %+v", uid, name, got, want)
	}
}

func (m *Meshnet) apiTopology(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	u, err := m.tClient.Topology("default").Unstructured(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	return u
}

// statusLinks is status.links of name in the API, by uid.
func (m *Meshnet) statusLinks(t *testing.T, name string) map[int]v1beta1.LinkStatus {
	t.Helper()
	out := map[int]v1beta1.LinkStatus{}
	for _, s := range linksOf(m.apiTopology(t, name)) {
		out[s.UID] = s
	}
	return out
}

// Each link's status says how it is wired and how it stands, a link that fails is reported without
// keeping the others from being wired, the changes are events, and the node end counts the traffic.
func TestReconcileLinkStatus(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	dummy(t, "vteptest3")
	dummy(t, "uplinktest3")
	if l, err := netlink.LinkByName("uplinktest3"); err == nil {
		_ = netlink.LinkSetUp(l)
	}
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	l := func(uid int64, peer, local, peerIntf, ip string) map[string]interface{} {
		return map[string]interface{}{"uid": uid, "peer_pod": peer, "local_intf": local, "peer_intf": peerIntf, "local_ip": ip}
	}
	linkB := l(31, "a", "eth1", "eth1", "10.31.0.2/30")
	a := topologyWithLinks("a", "10.0.0.1", nsA.Path(),
		l(31, "b", "eth1", "eth1", "10.31.0.1/30"),
		l(32, "c", "eth2", "eth1", "10.32.0.1/30"),
		withShaping(l(33, "localhost", "eth9", "uplinktest3", ""), map[string]interface{}{"delay": "10ms"}),
		l(34, "b", "eth3", "eth3", "not an address"))
	b := topologyWithLinks("b", "10.0.0.1", nsB.Path(), linkB, l(34, "a", "eth3", "eth3", ""))
	c := topologyWithLinks("c", "10.0.0.2", "/var/run/netns/elsewhere", l(32, "a", "eth1", "eth2", "10.32.0.3/30"))
	m := newTestMeshnet(t, a, b, c)
	m.nodeIntf, m.nodeName = "vteptest3", "w1"
	rec := record.NewFakeRecorder(50)
	m.recorder = rec
	m.topoCache.Put(b)
	if err := m.ReconcilePodLinks(context.Background(), b); err != nil {
		t.Fatalf("reconciling b: %v", err)
	}
	err := m.ReconcilePodLinks(context.Background(), a)
	if err == nil || !strings.Contains(err.Error(), "eth3") {
		t.Fatalf("a's pass returned %v, want the error of eth3", err)
	}
	statusOf := func(name string) map[int]v1beta1.LinkStatus {
		u, err := m.tClient.Topology("default").Unstructured(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		out := map[int]v1beta1.LinkStatus{}
		for _, s := range linksOf(u) {
			out[s.UID] = s
		}
		return out
	}
	st := statusOf("a")
	if s := st[31]; s.State != v1beta1.LinkUp || s.Transport != "veth" || s.Node != "w1" || s.IfIndex == 0 || s.MAC == "" || s.MTU != 1450 {
		t.Errorf("link 31, to b on this node: %+v", s)
	}
	if s := st[32]; s.State != v1beta1.LinkUp || s.Transport != "vxlan" || s.VNI != 32+vxlanBase {
		t.Errorf("link 32, to c across nodes: %+v", s)
	}
	if s := st[33]; s.State != v1beta1.LinkUp || s.Transport != "macvlan" || s.Shaping == nil || *s.Shaping != (v1beta1.Shaping{Delay: "10ms"}) || s.PeerShaping != nil {
		t.Errorf("link 33, the uplink with its own shaping: %+v", s)
	}
	if s := st[34]; s.State != v1beta1.LinkFailed || !strings.Contains(s.Error, "invalid CIDR") {
		t.Errorf("link 34, with a bad address: %+v", s)
	}
	// It leaves nothing half made: no temporary end in the pod, no node end.
	if wireutil.HostLinkExists(wireutil.HostEndName("default", "a", 34)) {
		t.Errorf("the failed link 34 left its node end")
	}
	_ = nsA.Do(func(_ ns.NetNS) error {
		list, _ := netlink.LinkList()
		for _, l := range list {
			if strings.HasPrefix(l.Attrs().Name, "mp") {
				t.Errorf("the failed link 34 left %s in the pod", l.Attrs().Name)
			}
		}
		return nil
	})

	// b goes: a's link to it is off, an event says so, and a's other links do not move.
	removeNS(t, nsB, wireutil.HostEndName("default", "b", 31), wireutil.HostEndName("default", "b", 34))
	m.mustReconcileStatus(t, topologyWithLinks("b", "", "", linkB), a)
	if s := statusOf("a")[31]; s.State != v1beta1.LinkOff || s.Transport != "" {
		t.Errorf("link 31 with b off: %+v", s)
	}
	var events []string
	for len(rec.Events) > 0 {
		events = append(events, <-rec.Events)
	}
	joined := strings.Join(events, "\n")
	for _, want := range []string{"Normal Wired eth1 to b wired, over veth, up", "Normal Wired eth2 to c wired, over vxlan, VNI 5032, up", "Warning WiringFailed eth3 to b", "Normal LinkDown eth1 to b down: the peer is off"} {
		if !strings.Contains(joined, want) {
			t.Errorf("events lack %q:\n%s", want, joined)
		}
	}

	// The node end of a link counts what its pod sends.
	before, _ := readNodeEnd(wireutil.HostEndName("default", "a", 32))
	_ = nsA.Do(func(_ ns.NetNS) error {
		c, err := net.Dial("udp4", "10.32.0.3:9")
		if err == nil {
			_, _ = c.Write(make([]byte, 1000))
			c.Close()
		}
		return nil
	})
	if after, ok := readNodeEnd(wireutil.HostEndName("default", "a", 32)); !ok || after.txBytes < before.txBytes+1000 {
		t.Errorf("the node end of link 32 counted %d bytes sent, from %d, after a 1000-byte datagram", after.txBytes, before.txBytes)
	}
}

// mustReconcileStatus is mustReconcile for passes that write status and may report a link's error.
func (m *Meshnet) mustReconcileStatus(t *testing.T, topos ...*unstructured.Unstructured) {
	t.Helper()
	for _, topo := range topos {
		m.putAPI(t, topo)
		m.topoCache.Put(topo)
	}
	for _, topo := range topos {
		_ = m.ReconcilePodLinks(context.Background(), topo)
	}
}

// putAPI makes the fake API hold topo as the test means it, as the plugin and the backend would have
// written it, since a status write puts the API's copy back in the cache. Its links' status stays.
func (m *Meshnet) putAPI(t *testing.T, topo *unstructured.Unstructured) {
	t.Helper()
	ctx := context.Background()
	cur, err := m.tClient.Topology(topo.GetNamespace()).Unstructured(ctx, topo.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading %s from the fake API: %v", topo.GetName(), err)
	}
	next := topo.DeepCopy()
	next.SetResourceVersion(cur.GetResourceVersion())
	if links, found, _ := unstructured.NestedSlice(cur.Object, "status", "links"); found {
		_ = unstructured.SetNestedSlice(next.Object, links, "status", "links")
	}
	if _, err := m.tClient.Topology(topo.GetNamespace()).Update(ctx, next, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("writing %s to the fake API: %v", topo.GetName(), err)
	}
}

// The orphan pass removes the segmenting hop of a node end that is gone, keeps one whose node end is
// there, and leaves alone a link of the node that only looks like a hop by its name.
func TestCleanupOrphanedSegmenters(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	nsA := newNS(t)
	defer nsA.Close()
	var ends []wireutil.PodEnd
	for _, uid := range []int64{31, 32} {
		cfg := wireutil.PodLinkConfig{PodName: "a", PeerPodName: "b", LinkUID: uid, KubeNs: "default", LocalIntf: fmt.Sprintf("eth%d", uid-30)}
		end := wireutil.NewPodEnd(nsA.Path(), cfg, 1450)
		if _, err := wireutil.EnsurePodEnd(end); err != nil {
			t.Fatalf("EnsurePodEnd(%s): %v", cfg.LocalIntf, err)
		}
		if err := wireutil.SetSegmenter(end.Host, true); err != nil {
			t.Fatalf("SetSegmenter(%s): %v", end.Host, err)
		}
		host, hop := end.Host, wireutil.SegmenterName(end.Host)
		t.Cleanup(func() {
			_ = wireutil.RemoveSegmenter(host)
			_ = wireutil.RemoveHostLink(host)
		})
		if !wireutil.HostLinkExists(hop) {
			t.Fatalf("no segmenting hop %s for %s", hop, host)
		}
		ends = append(ends, end)
	}
	lookalike := "ms0000test"
	if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: lookalike}}); err != nil {
		t.Fatalf("adding %s: %v", lookalike, err)
	}
	t.Cleanup(func() { _ = wireutil.RemoveHostLink(lookalike) })
	// The first pod end goes, taking its node end along.
	if err := wireutil.RemoveHostLink(ends[0].Host); err != nil {
		t.Fatalf("removing %s: %v", ends[0].Host, err)
	}
	m := &Meshnet{}
	if err := m.CleanupOrphanedHostLinks(context.Background()); err != nil {
		t.Fatalf("CleanupOrphanedHostLinks: %v", err)
	}
	if wireutil.HostLinkExists(wireutil.SegmenterName(ends[0].Host)) {
		t.Errorf("the hop of the gone node end %s outlived it", ends[0].Host)
	}
	if !wireutil.HostLinkExists(wireutil.SegmenterName(ends[1].Host)) {
		t.Errorf("the hop of %s went with its node end still there", ends[1].Host)
	}
	if !wireutil.HostLinkExists(lookalike) {
		t.Errorf("the orphan pass removed %s, a dummy that only looks like a hop", lookalike)
	}
}

// A pod made again comes back with the MAC it had: an end that declares none derives it from the
// cluster, its namespace, its pod and its interface, so the neighbour, whose end is never remade,
// still knows it. A daemon without the cluster's identity leaves the kernel's random one.
func TestReconcileRemadeKeepsMAC(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges. Run test with sudo")
	}
	InitLogger()
	nsA, nsB := newNS(t), newNS(t)
	defer nsA.Close()
	linkA := map[string]interface{}{"uid": int64(31), "peer_pod": "b", "local_intf": "eth1", "peer_intf": "eth1", "local_ip": "10.31.0.1/30"}
	linkB := map[string]interface{}{"uid": int64(31), "peer_pod": "a", "local_intf": "eth1", "peer_intf": "eth1", "local_ip": "10.31.0.2/30"}
	a := topologyWithLinks("a", "10.0.0.1", nsA.Path(), linkA)
	b := topologyWithLinks("b", "10.0.0.1", nsB.Path(), linkB)
	m := newTestMeshnet(t, a, b)
	cluster := "4f2b9d6e-1c1a-4b55-9a57-0d2f6f2b7c11"
	m.clusterID.Store(&cluster)
	m.mustReconcile(t, a, b)
	macOf := func(netNS ns.NetNS) string { return linkOf(netNS, "eth1").Attrs().HardwareAddr.String() }
	wantA, wantB := wireutil.DerivedMAC(cluster, "default", "a", "eth1"), wireutil.DerivedMAC(cluster, "default", "b", "eth1")
	if macOf(nsA) != wantA || macOf(nsB) != wantB || wantA == wantB {
		t.Fatalf("born with %s and %s, want the derived %s and %s", macOf(nsA), macOf(nsB), wantA, wantB)
	}
	kept := linkIndex(t, nsA, "eth1")

	// b is made again, twice.
	last := nsB
	for i := 0; i < 2; i++ {
		removeNS(t, last, wireutil.HostEndName("default", "b", 31))
		m.mustReconcile(t, topologyWithLinks("b", "", "", linkB), a)
		last = newNS(t)
		m.mustReconcile(t, topologyWithLinks("b", "10.0.0.1", last.Path(), linkB), a)
		if got := macOf(last); got != wantB {
			t.Fatalf("b made again (%d) has %s, want the %s it had", i+1, got, wantB)
		}
		if linkIndex(t, nsA, "eth1") != kept || macOf(nsA) != wantA {
			t.Fatalf("a eth1 was remade or changed its MAC when b was made again")
		}
	}
	if !udpReaches(t, nsA, last, "10.31.0.2") {
		t.Fatalf("a datagram from a did not reach the b made again")
	}
	defer last.Close()

	// Without the cluster's identity the end is born as before, with a MAC of the kernel's.
	nsC, nsD := newNS(t), newNS(t)
	defer nsC.Close()
	defer nsD.Close()
	c := topologyWithLinks("c", "10.0.0.1", nsC.Path(), map[string]interface{}{"uid": int64(32), "peer_pod": "d", "local_intf": "eth1", "peer_intf": "eth1"})
	d := topologyWithLinks("d", "10.0.0.1", nsD.Path(), map[string]interface{}{"uid": int64(32), "peer_pod": "c", "local_intf": "eth1", "peer_intf": "eth1"})
	m2 := newTestMeshnet(t, c, d)
	m2.mustReconcile(t, c, d)
	if got := macOf(nsC); got == wireutil.DerivedMAC(cluster, "default", "c", "eth1") || got == "" {
		t.Errorf("c eth1 has %s without a cluster identity, want one of the kernel's", got)
	}
}

func withShaping(l, shaping map[string]interface{}) map[string]interface{} {
	l["shaping"] = shaping
	return l
}
