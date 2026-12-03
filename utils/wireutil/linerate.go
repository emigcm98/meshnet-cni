package wireutil

import (
	"fmt"
	"math"

	"github.com/vishvananda/netlink"
)

// A link's line rate is the speed of its cable, apart from its shaping and under it: a tbf at the root
// of the interface, with the shaping as its child, so the lower of the two rates wins and either one
// changes without touching the other. Without a line rate the shaping stays at the root, as it was
// before line rates existed. Handles keep the two trees apart: the shaping alone is 1:, the cable is
// 2: and its child takes the handle of its kind.
var (
	cableHandle = netlink.MakeHandle(2, 0)
	cableChild  = netlink.MakeHandle(2, 1)
	childHandle = map[string]uint32{"netem": netlink.MakeHandle(10, 0), "tbf": netlink.MakeHandle(11, 0), "bfifo": netlink.MakeHandle(12, 0)}
	// otherNetem takes the place of a netem under the cable that cannot change in place, since a tbf
	// whose child is deleted drops everything and a new child has to come in under another handle.
	otherNetem = netlink.MakeHandle(13, 0)
	// A netem with a distribution has a pair of its own, as it has at the root.
	tableNetem      = netlink.MakeHandle(14, 0)
	otherTableNetem = netlink.MakeHandle(15, 0)
)

// childHandles are the two handles a shaping q takes under the cable: a netem that cannot change in
// place comes in under the one its old one does not have, and a netem with a distribution has its own.
func childHandles(q netlink.Qdisc) (uint32, uint32) {
	if n, ok := q.(*netem); ok && n.table != nil {
		return tableNetem, otherTableNetem
	}
	if q.Type() == "netem" {
		return childHandle["netem"], otherNetem
	}
	h := childHandle[q.Type()]
	return h, h
}

// The cable's bucket holds 1 ms of its rate, so from about a gigabit a 64 KB GSO frame goes whole and
// below it the tbf cuts frames into segments; its queue, when no shaping holds one, 100 ms of the rate,
// at least lineRateQueueFrames full frames, so TCP keeps a window at the lowest rates.
const (
	lineRateBucketTime  = 0.001
	lineRateQueueTime   = 0.1
	lineRateQueueFrames = 16
	ethFrame            = 1514
	// frameHeader is what a frame adds to the MTU: Ethernet and a VLAN tag.
	frameHeader = 18
)

// ValidateLineRate says whether v is a line rate the daemon can apply; empty is none.
func ValidateLineRate(v string) error {
	if v == "" {
		return nil
	}
	_, err := parseRate(v)
	return err
}

// LineRateSizes returns the bucket and the queue, in bytes, of a cable of rate bytes per second on an
// interface of MTU mtu: the bucket takes at least two of its frames, and the queue, which is what a
// shaping without a queue of its own would need to hold the same, includes the bucket.
func LineRateSizes(rate uint64, mtu int) (bucket, queue uint32) {
	b := math.Max(float64(rate)*lineRateBucketTime, float64(2*(mtu+frameHeader)))
	q := math.Max(float64(rate)*lineRateQueueTime, lineRateQueueFrames*ethFrame) + b
	return uint32(math.Round(min(b, math.MaxUint32))), uint32(math.Round(min(q, math.MaxUint32)))
}

// cableQdisc is the tbf of a cable of rate lineRate at the root of the link with index linkIndex.
func cableQdisc(linkIndex int, lineRate string, mtu int) (*netlink.Tbf, error) {
	rate, err := parseRate(lineRate)
	if err != nil {
		return nil, fmt.Errorf("line rate: %w", err)
	}
	bucket, queue := LineRateSizes(rate, mtu)
	return &netlink.Tbf{
		QdiscAttrs: netlink.QdiscAttrs{LinkIndex: linkIndex, Handle: cableHandle, Parent: netlink.HANDLE_ROOT},
		Rate:       rate,
		Buffer:     netlink.Xmittime(rate, bucket),
		Limit:      queue,
	}, nil
}

// cableQueue is the bfifo under a cable that no shaping holds a queue for; its limit comes from the tbf.
func cableQueue(linkIndex int) netlink.Qdisc {
	return &netlink.GenericQdisc{
		QdiscAttrs: netlink.QdiscAttrs{LinkIndex: linkIndex, Handle: childHandle["bfifo"], Parent: cableChild},
		QdiscType:  "bfifo",
	}
}

// childOf returns the qdisc under the cable of l, nil when there is none or it is the bfifo the tbf
// made itself, which the kernel leaves out of its dumps.
func childOf(l netlink.Link) (netlink.Qdisc, error) {
	qdiscs, err := netlink.QdiscList(l)
	if err != nil {
		return nil, err
	}
	for _, q := range qdiscs {
		if q.Attrs().Parent == cableChild {
			return q, nil
		}
	}
	return nil, nil
}

// isCable says whether q is the root tbf of a cable.
func isCable(q netlink.Qdisc) bool {
	return q != nil && q.Type() == "tbf" && q.Attrs().Handle == cableHandle
}

// setShaping puts on l its cable lineRate ("" for none) and its shaping s (nil for none), for frames
// of MTU mtu, and changes in place what it can: the cable's rate keeps the shaping and its queue, the
// shaping keeps the cable. Adding or removing the cable under a shaping rebuilds the tree, since a
// qdisc cannot move under a new parent.
func setShaping(l netlink.Link, lineRate string, s *Shaping, mtu int) error {
	if lineRate == "" {
		if cur, err := rootQdisc(l); err != nil {
			return err
		} else if isCable(cur) {
			if err := netlink.QdiscDel(cur); err != nil {
				return fmt.Errorf("failed to remove the line rate: %w", err)
			}
		}
		return setRootShaping(l, s)
	}
	idx := l.Attrs().Index
	cable, err := cableQdisc(idx, lineRate, mtu)
	if err != nil {
		return err
	}
	var child netlink.Qdisc
	if s != nil {
		if child, err = s.BuildQdisc(idx); err != nil {
			return err
		}
		child.Attrs().Parent = cableChild
		child.Attrs().Handle, _ = childHandles(child)
	}
	cur, err := rootQdisc(l)
	if err != nil {
		return err
	}
	if !isCable(cur) && cur != nil && (cur.Type() == "netem" || cur.Type() == "tbf") {
		if err := netlink.QdiscDel(cur); err != nil {
			return fmt.Errorf("failed to remove %s to put the line rate under it: %w", cur.Type(), err)
		}
	}
	// A new tbf makes a bfifo of its limit for its child, and a changed one sets the limit of a fifo
	// child and leaves any other child as it is.
	if err := netlink.QdiscReplace(cable); err != nil {
		return fmt.Errorf("failed to set the line rate: %w", err)
	}
	if child == nil {
		// A tbf whose child is deleted drops everything, so a shaping taken off leaves the queue.
		cur, err := childOf(l)
		if err != nil {
			return err
		}
		if cur != nil && (cur.Type() == "netem" || cur.Type() == "tbf") {
			q := cableQueue(idx)
			if err := netlink.QdiscReplace(q); err != nil {
				return fmt.Errorf("failed to put the line rate's queue back: %w", err)
			}
			// The bfifo takes its limit from the tbf, which sets the limit of a fifo child.
			if err := netlink.QdiscChange(cable); err != nil {
				return fmt.Errorf("failed to size the line rate's queue: %w", err)
			}
		}
		return nil
	}
	// A child of the same kind, and for a netem with or without a distribution as the new one, changes in
	// place under its handle, unless it is a netem that would keep part of the old one, which comes in
	// fresh under the other handle of its pair.
	first, second := childHandles(child)
	if cur, err := childOf(l); err != nil {
		return err
	} else if cur != nil && cur.Type() == child.Type() && (cur.Attrs().Handle == first || cur.Attrs().Handle == second) {
		child.Attrs().Handle = cur.Attrs().Handle
		if staleNetem(cur, child) {
			child.Attrs().Handle = first
			if cur.Attrs().Handle == first {
				child.Attrs().Handle = second
			}
		}
	}
	if err := replaceQdisc(child); err != nil {
		return fmt.Errorf("failed to set %s under the line rate: %w", child.Type(), err)
	}
	return nil
}

// treeIs says whether l carries the tree of lineRate and s in kind: the cable's tbf at the root with the
// shaping's kind or a fifo under it, or without a cable the shaping's kind at the root, or neither. It
// lists the qdiscs once, since a listing dumps those of the whole node.
func treeIs(l netlink.Link, lineRate string, s *Shaping) bool {
	qdiscs, err := netlink.QdiscList(l)
	if err != nil {
		return false
	}
	var root, child netlink.Qdisc
	for _, q := range qdiscs {
		switch {
		case q.Attrs().Parent == netlink.HANDLE_ROOT && q.Type() != "noqueue":
			root = q
		case q.Attrs().Parent == cableChild:
			child = q
		}
	}
	if lineRate == "" {
		if s == nil {
			return root == nil || (root.Type() != "netem" && root.Type() != "tbf")
		}
		return root != nil && root.Type() == qdiscKind(s) && !isCable(root)
	}
	if !isCable(root) {
		return false
	}
	if s == nil {
		return child == nil || child.Type() == "bfifo"
	}
	return child != nil && child.Type() == qdiscKind(s)
}
