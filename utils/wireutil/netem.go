package wireutil

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// The netem attributes the netlink library has no constants for, from the kernel's pkt_sched.h.
const (
	tcaNetemSlot = 12
	netemLossGE  = 2
)

// netem is a netem as the daemon sends it: the library's, and what the library leaves out, a table for
// its jitter, a Gilbert-Elliott loss and slots.
type netem struct {
	*netlink.Netem
	// table is the jitter's distribution, nil for uniform.
	table []int16
	// ge is the Gilbert-Elliott loss, nil for netem's random loss.
	ge *geModel
	// slot is all zeros for none.
	slot netemSlot
}

// geModel is the kernel's tc_netem_gemodel: the chances, of 2^32-1, to go bad, to go good, to keep a
// packet in the bad state and to lose one in the good state.
type geModel struct{ p, r, h, k1 uint32 }

// netemSlot is the kernel's tc_netem_slot without its distribution: delays in ns, and 0 for no cap.
type netemSlot struct {
	minDelay, maxDelay int64
	packets, bytes     int32
}

// asNetem returns the library's netem in q, nil when q is not a netem.
func asNetem(q netlink.Qdisc) *netlink.Netem {
	switch q := q.(type) {
	case *netlink.Netem:
		return q
	case *netem:
		return q.Netem
	}
	return nil
}

// replaceQdisc puts q on its link as tc qdisc replace does.
func replaceQdisc(q netlink.Qdisc) error {
	if n, ok := q.(*netem); ok {
		return n.replace()
	}
	return netlink.QdiscReplace(q)
}

// replace sends n as tc qdisc replace does, in the network namespace of the caller. It and options are
// adapted from the netlink library's qdiscModify and qdiscPayload (github.com/vishvananda/netlink,
// qdisc_linux.go at 574e8aea312c, Apache License 2.0), changed to add what the library leaves out; see
// NOTICE.
func (n *netem) replace() error {
	req := nl.NewNetlinkRequest(unix.RTM_NEWQDISC, unix.NLM_F_CREATE|unix.NLM_F_REPLACE|unix.NLM_F_ACK)
	base := n.Attrs()
	req.AddData(&nl.TcMsg{Family: nl.FAMILY_ALL, Ifindex: int32(base.LinkIndex), Handle: base.Handle, Parent: base.Parent})
	req.AddData(nl.NewRtAttr(nl.TCA_KIND, nl.ZeroTerminated("netem")))
	req.AddData(n.options())
	_, err := req.Execute(unix.NETLINK_ROUTE, 0)
	return err
}

// options are the netem's TCA_OPTIONS: the library's, attribute for attribute, then the table, the
// Gilbert-Elliott loss and the slots. A change without a loss model takes the netem back to random loss,
// and one without slots keeps the old ones, so the slots always go, all zeros for none.
func (n *netem) options() *nl.RtAttr {
	q := n.Netem
	opt := nl.TcNetemQopt{Latency: q.Latency, Limit: q.Limit, Loss: q.Loss, Gap: q.Gap, Duplicate: q.Duplicate, Jitter: q.Jitter}
	options := nl.NewRtAttr(nl.TCA_OPTIONS, opt.Serialize())
	corr := nl.TcNetemCorr{DelayCorr: q.DelayCorr, LossCorr: q.LossCorr, DupCorr: q.DuplicateCorr}
	if corr.DelayCorr > 0 || corr.LossCorr > 0 || corr.DupCorr > 0 {
		options.AddRtAttr(nl.TCA_NETEM_CORR, corr.Serialize())
	}
	if q.CorruptProb > 0 {
		c := nl.TcNetemCorrupt{Probability: q.CorruptProb, Correlation: q.CorruptCorr}
		options.AddRtAttr(nl.TCA_NETEM_CORRUPT, c.Serialize())
	}
	if q.ReorderProb > 0 {
		r := nl.TcNetemReorder{Probability: q.ReorderProb, Correlation: q.ReorderCorr}
		options.AddRtAttr(nl.TCA_NETEM_REORDER, r.Serialize())
	}
	if q.Rate64 > 0 {
		rate := nl.TcNetemRate{}
		if q.Rate64 >= uint64(1<<32) {
			options.AddRtAttr(nl.TCA_NETEM_RATE64, nl.Uint64Attr(q.Rate64))
			rate.Rate = ^uint32(0)
		} else {
			rate.Rate = uint32(q.Rate64)
		}
		options.AddRtAttr(nl.TCA_NETEM_RATE, rate.Serialize())
	}
	native := nl.NativeEndian()
	if n.table != nil {
		b := make([]byte, 2*len(n.table))
		for i, v := range n.table {
			native.PutUint16(b[2*i:], uint16(v))
		}
		options.AddRtAttr(nl.TCA_NETEM_DELAY_DIST, b)
	}
	if g := n.ge; g != nil {
		b := make([]byte, 16)
		for i, v := range []uint32{g.p, g.r, g.h, g.k1} {
			native.PutUint32(b[4*i:], v)
		}
		options.AddRtAttr(nl.TCA_NETEM_LOSS, nil).AddRtAttr(netemLossGE, b)
	}
	options.AddRtAttr(tcaNetemSlot, n.slot.serialize(native))
	return options
}

// serialize lays the slots out as tc_netem_slot, with no distribution.
func (s netemSlot) serialize(native binary.ByteOrder) []byte {
	b := make([]byte, 40)
	native.PutUint64(b[0:], uint64(s.minDelay))
	native.PutUint64(b[8:], uint64(s.maxDelay))
	native.PutUint32(b[16:], uint32(s.packets))
	native.PutUint32(b[20:], uint32(s.bytes))
	return b
}

// fraction is a percentage as the kernel takes a chance, of 2^32-1, rounded as tc rounds it.
func fraction(pct float64) uint32 {
	return uint32(math.RoundToEven(pct / 100 * math.MaxUint32))
}

// build reads g with tc's defaults: R 100% less P, 1-H 100% and 1-K 0%. Each value but P needs the one
// before it, as on tc's command line.
func (g *Gemodel) build(errs *[]error) *geModel {
	if g.P == "" {
		*errs = append(*errs, errors.New("gemodel needs p"))
		return nil
	}
	pct := func(field, v string) float64 {
		p, err := parsePercent64(v)
		if err != nil {
			*errs = append(*errs, fmt.Errorf("gemodel %s: %w", field, err))
		}
		return p
	}
	p := pct("p", g.P)
	m := &geModel{p: fraction(p), r: fraction(100 - p)}
	if g.R != "" {
		m.r = fraction(pct("r", g.R))
	}
	if g.OneMinusH != "" {
		if g.R == "" {
			*errs = append(*errs, errors.New("gemodel 1-h needs r"))
		}
		m.h = math.MaxUint32 - fraction(pct("1-h", g.OneMinusH))
	}
	if g.OneMinusK != "" {
		if g.OneMinusH == "" {
			*errs = append(*errs, errors.New("gemodel 1-k needs 1-h"))
		}
		m.k1 = fraction(pct("1-k", g.OneMinusK))
	}
	return m
}

// build reads sl as tc does, the maximum delay the minimum when absent.
func (sl *Slot) build(errs *[]error) netemSlot {
	var out netemSlot
	if sl.MinDelay == "" {
		*errs = append(*errs, errors.New("slot needs a min_delay"))
		return out
	}
	minUs := optional(errs, "slot min_delay", sl.MinDelay, parseTime)
	maxUs := minUs
	if sl.MaxDelay != "" {
		maxUs = optional(errs, "slot max_delay", sl.MaxDelay, parseTime)
		if maxUs < minUs {
			*errs = append(*errs, fmt.Errorf("slot max_delay %s is under its min_delay %s", sl.MaxDelay, sl.MinDelay))
		}
	}
	for _, c := range []struct {
		field string
		v     int
	}{{"packets", sl.Packets}, {"bytes", sl.Bytes}} {
		if c.v < 0 || c.v > math.MaxInt32 {
			*errs = append(*errs, fmt.Errorf("slot %s %d is not a count", c.field, c.v))
		}
	}
	out.minDelay, out.maxDelay = int64(minUs)*1000, int64(maxUs)*1000
	out.packets, out.bytes = int32(min(max(sl.Packets, 0), math.MaxInt32)), int32(min(max(sl.Bytes, 0), math.MaxInt32))
	return out
}
