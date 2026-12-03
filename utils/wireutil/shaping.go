package wireutil

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
)

// Shaping is a netem (the default) or a tbf for one direction of a link, with tc's units. It is the
// Topology's, carried as it is declared.
type Shaping struct {
	Qdisc              string
	Delay              string
	Jitter             string
	DelayCorrelation   string
	Loss               string
	LossCorrelation    string
	Duplicate          string
	Corrupt            string
	Reorder            string
	ReorderCorrelation string
	Limit              int
	Rate               string
	Burst              string
	Latency            string
	Distribution       string
	Gemodel            *Gemodel
	Slot               *Slot
}

// Gemodel is netem's Gilbert-Elliott loss, tc's loss gemodel P [R [1-H [1-K]]], as it is declared.
type Gemodel struct {
	P, R, OneMinusH, OneMinusK string
}

// Slot is netem's slots, tc's slot MIN_DELAY [MAX_DELAY] [packets N] [bytes N], as it is declared.
type Slot struct {
	MinDelay, MaxDelay string
	Packets, Bytes     int
}

// The defaults of a tbf, KubeNDT's: a 32kbit bucket and 50 ms of queue.
const (
	tbfDefaultBurst   = "32kbit"
	tbfDefaultLatency = "50ms"
)

// String is the canonical form of s, for its digest; empty for no shaping.
func (s *Shaping) String() string {
	if s == nil {
		return ""
	}
	q := s.Qdisc
	if q == "" {
		q = "netem"
	}
	str := fmt.Sprintf("%s delay=%s jitter=%s dcorr=%s loss=%s lcorr=%s dup=%s corrupt=%s reorder=%s rcorr=%s limit=%d rate=%s burst=%s latency=%s",
		q, s.Delay, s.Jitter, s.DelayCorrelation, s.Loss, s.LossCorrelation, s.Duplicate, s.Corrupt, s.Reorder, s.ReorderCorrelation, s.Limit, s.Rate, s.Burst, s.Latency)
	// What came after v1.0.0 goes only when declared, so a shaping without it keeps its digest.
	if s.Distribution != "" {
		str += " dist=" + s.Distribution
	}
	if g := s.Gemodel; g != nil {
		str += fmt.Sprintf(" gemodel=%s/%s/%s/%s", g.P, g.R, g.OneMinusH, g.OneMinusK)
	}
	if sl := s.Slot; sl != nil {
		str += fmt.Sprintf(" slot=%s/%s/%d/%d", sl.MinDelay, sl.MaxDelay, sl.Packets, sl.Bytes)
	}
	return str
}

// splitUnit cuts a tc value into its number and its unit.
func splitUnit(v string) (float64, string, error) {
	v = strings.TrimSpace(v)
	i := 0
	for i < len(v) && (v[i] >= '0' && v[i] <= '9' || v[i] == '.') {
		i++
	}
	n, err := strconv.ParseFloat(v[:i], 64)
	if err != nil || i == 0 {
		return 0, "", fmt.Errorf("%q is not a number with a unit", v)
	}
	return n, strings.ToLower(v[i:]), nil
}

// parseTime reads a tc time (100ms, 1.5s, 500us) into microseconds.
func parseTime(v string) (uint32, error) {
	n, unit, err := splitUnit(v)
	if err != nil {
		return 0, err
	}
	var us float64
	switch unit {
	case "us", "usec", "usecs":
		us = n
	case "ms", "msec", "msecs":
		us = n * 1e3
	case "s", "sec", "secs":
		us = n * 1e6
	default:
		return 0, fmt.Errorf("%q: the time needs a unit, us, ms or s", v)
	}
	if us > math.MaxUint32 {
		return 0, fmt.Errorf("%q is too long", v)
	}
	return uint32(math.Round(us)), nil
}

// parsePercent reads 1% or 1 into a percentage.
func parsePercent(v string) (float32, error) {
	n, err := parsePercent64(v)
	return float32(n), err
}

func parsePercent64(v string) (float64, error) {
	n, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(v), "%"), 64)
	if err != nil || n < 0 || n > 100 {
		return 0, fmt.Errorf("%q is not a percentage", v)
	}
	return n, nil
}

// parseRate reads a tc rate (10mbit, 100kbps, 1gibit) into bytes per second.
func parseRate(v string) (uint64, error) {
	n, unit, err := splitUnit(v)
	if err != nil {
		return 0, err
	}
	mult := map[string]float64{"": 1, "k": 1e3, "m": 1e6, "g": 1e9, "t": 1e12, "ki": 1 << 10, "mi": 1 << 20, "gi": 1 << 30, "ti": 1 << 40}
	var bits float64
	switch {
	case strings.HasSuffix(unit, "bit"):
		m, ok := mult[strings.TrimSuffix(unit, "bit")]
		if !ok {
			return 0, fmt.Errorf("%q: unknown rate unit", v)
		}
		bits = n * m
	case strings.HasSuffix(unit, "bps"):
		m, ok := mult[strings.TrimSuffix(unit, "bps")]
		if !ok {
			return 0, fmt.Errorf("%q: unknown rate unit", v)
		}
		bits = n * m * 8
	default:
		return 0, fmt.Errorf("%q: the rate needs a unit, as 10mbit", v)
	}
	if bits < 8 {
		return 0, fmt.Errorf("%q is too low a rate", v)
	}
	return uint64(bits / 8), nil
}

// parseSize reads a tc size (32kbit, 4kb, 4096) into bytes.
func parseSize(v string) (uint32, error) {
	n, unit, err := splitUnit(v)
	if err != nil {
		return 0, err
	}
	mult := map[string]float64{"": 1, "b": 1, "k": 1 << 10, "kb": 1 << 10, "m": 1 << 20, "mb": 1 << 20, "g": 1 << 30, "gb": 1 << 30,
		"kbit": 1 << 7, "mbit": 1 << 17, "gbit": 1 << 27}
	m, ok := mult[unit]
	if !ok {
		return 0, fmt.Errorf("%q: unknown size unit", v)
	}
	if n*m > math.MaxUint32 {
		return 0, fmt.Errorf("%q is too large", v)
	}
	return uint32(n * m), nil
}

// optional parses v with parse when it is set.
func optional[T any](errs *[]error, field, v string, parse func(string) (T, error)) T {
	var zero T
	if v == "" {
		return zero
	}
	out, err := parse(v)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s: %w", field, err))
	}
	return out
}

// The handles of a shaping at the root: a netem with a distribution has its own, since the kernel keeps
// a netem's table across a change, never shows it and cannot take it away, so entering or leaving one
// is a change of handle, which makes the netem again.
var (
	shapingHandle  = netlink.MakeHandle(1, 0)
	tableNetemRoot = netlink.MakeHandle(3, 0)
)

// BuildQdisc builds the root qdisc s describes on the link with index linkIndex: a tbf, or a netem as
// the daemon sends it, which carries what the netlink library leaves out.
func (s *Shaping) BuildQdisc(linkIndex int) (netlink.Qdisc, error) {
	attrs := netlink.QdiscAttrs{LinkIndex: linkIndex, Handle: shapingHandle, Parent: netlink.HANDLE_ROOT}
	var errs []error
	netemOnly := map[string]string{"delay": s.Delay, "jitter": s.Jitter, "delay_correlation": s.DelayCorrelation, "loss": s.Loss,
		"loss_correlation": s.LossCorrelation, "duplicate": s.Duplicate, "corrupt": s.Corrupt, "reorder": s.Reorder, "reorder_correlation": s.ReorderCorrelation,
		"distribution": s.Distribution}
	if s.Gemodel != nil {
		netemOnly["gemodel"] = "set"
	}
	if s.Slot != nil {
		netemOnly["slot"] = "set"
	}
	switch s.Qdisc {
	case "", "netem":
		if s.Burst != "" || s.Latency != "" {
			errs = append(errs, errors.New("burst and latency are a tbf's"))
		}
		n := netlink.NetemQdiscAttrs{
			Latency:     optional(&errs, "delay", s.Delay, parseTime),
			Jitter:      optional(&errs, "jitter", s.Jitter, parseTime),
			DelayCorr:   optional(&errs, "delay_correlation", s.DelayCorrelation, parsePercent),
			Loss:        optional(&errs, "loss", s.Loss, parsePercent),
			LossCorr:    optional(&errs, "loss_correlation", s.LossCorrelation, parsePercent),
			Duplicate:   optional(&errs, "duplicate", s.Duplicate, parsePercent),
			CorruptProb: optional(&errs, "corrupt", s.Corrupt, parsePercent),
			ReorderProb: optional(&errs, "reorder", s.Reorder, parsePercent),
			ReorderCorr: optional(&errs, "reorder_correlation", s.ReorderCorrelation, parsePercent),
			Rate64:      optional(&errs, "rate", s.Rate, parseRate),
		}
		if s.Limit < 0 {
			errs = append(errs, fmt.Errorf("limit %d is not a queue length", s.Limit))
		}
		n.Limit = uint32(max(s.Limit, 0))
		if n.Jitter > 0 && n.Latency == 0 {
			errs = append(errs, errors.New("a jitter needs a delay"))
		}
		if s.DelayCorrelation != "" && n.Jitter == 0 {
			errs = append(errs, errors.New("a delay correlation needs a jitter"))
		}
		if n.ReorderProb > 0 && n.Latency == 0 {
			errs = append(errs, errors.New("reordering needs a delay"))
		}
		q := &netem{}
		if s.Distribution != "" {
			table, err := distributionTable(s.Distribution)
			if err != nil {
				errs = append(errs, err)
			} else if n.Jitter == 0 {
				errs = append(errs, errors.New("a distribution needs a jitter"))
			}
			q.table = table
			attrs.Handle = tableNetemRoot
		}
		if s.Gemodel != nil {
			if s.Loss != "" || s.LossCorrelation != "" {
				errs = append(errs, errors.New("gemodel takes the place of loss and loss_correlation"))
			}
			q.ge = s.Gemodel.build(&errs)
		}
		if s.Slot != nil {
			q.slot = s.Slot.build(&errs)
		}
		if len(errs) > 0 {
			return nil, errors.Join(errs...)
		}
		q.Netem = netlink.NewNetem(attrs, n)
		return q, nil
	case "tbf":
		for _, field := range slices.Sorted(maps.Keys(netemOnly)) {
			if netemOnly[field] != "" {
				errs = append(errs, fmt.Errorf("%s is a netem's", field))
			}
		}
		if s.Limit != 0 {
			errs = append(errs, errors.New("limit is a netem's; a tbf's queue is its latency"))
		}
		if s.Rate == "" {
			errs = append(errs, errors.New("a tbf needs a rate"))
		}
		burstV, latencyV := s.Burst, s.Latency
		if burstV == "" {
			burstV = tbfDefaultBurst
		}
		if latencyV == "" {
			latencyV = tbfDefaultLatency
		}
		rate := optional(&errs, "rate", s.Rate, parseRate)
		burst := optional(&errs, "burst", burstV, parseSize)
		latency := optional(&errs, "latency", latencyV, parseTime)
		if len(errs) > 0 {
			return nil, errors.Join(errs...)
		}
		// As tc does: the bucket in ticks, and the queue whatever the rate drains in the latency.
		limit := float64(rate)*float64(latency)/1e6 + float64(burst)
		return &netlink.Tbf{
			QdiscAttrs: attrs,
			Rate:       rate,
			Buffer:     netlink.Xmittime(rate, burst),
			Limit:      uint32(min(limit, math.MaxUint32)),
		}, nil
	default:
		return nil, fmt.Errorf("qdisc %q: netem or tbf", s.Qdisc)
	}
}

// shapingAliasPrefix starts the alias of a node end, which carries the digest of its shaping and,
// when it has one, its line rate.
const shapingAliasPrefix = "meshnet-shaping/"

// shapingAlias is the alias of a node end that carries the line rate lineRate and the shaping s for
// frames of MTU mtu; one without a line rate keeps the alias it had before line rates existed.
func shapingAlias(lineRate string, s *Shaping, mtu int) string {
	a := shapingAliasPrefix + digest(s.String())
	if lineRate != "" {
		a += fmt.Sprintf(" line_rate=%s mtu=%d", lineRate, mtu)
	}
	return a
}

// carriedOf reads from the alias of a node end the digest of its shaping and its line rate.
func carriedOf(alias string) (shaping, lineRate string, ok bool) {
	rest, found := strings.CutPrefix(alias, shapingAliasPrefix)
	fields := strings.Fields(rest)
	if !found || len(fields) == 0 {
		return "", "", false
	}
	for _, f := range fields[1:] {
		if v, found := strings.CutPrefix(f, "line_rate="); found {
			lineRate = v
		}
	}
	return fields[0], lineRate, true
}

// rootQdiscIs says whether the root qdisc of l is of kind.
func rootQdiscIs(l netlink.Link, kind string) bool {
	q, err := rootQdisc(l)
	return err == nil && q != nil && q.Type() == kind
}

// rootQdisc returns the root qdisc of l other than the default, nil when it has none.
func rootQdisc(l netlink.Link) (netlink.Qdisc, error) {
	qdiscs, err := netlink.QdiscList(l)
	if err != nil {
		return nil, err
	}
	for _, q := range qdiscs {
		if q.Attrs().Parent == netlink.HANDLE_ROOT && q.Type() != "noqueue" {
			return q, nil
		}
	}
	return nil, nil
}

// staleNetem says whether changing the netem cur into want in place would keep part of cur: the
// kernel keeps a rate, a reordering, a corruption or correlations that a change leaves out, and the
// netlink library leaves each of them out when it is zero.
func staleNetem(cur, want netlink.Qdisc) bool {
	c, ok := cur.(*netlink.Netem)
	w := asNetem(want)
	if !ok || w == nil {
		return false
	}
	return (c.Rate64 > 0 && w.Rate64 == 0) || (c.ReorderProb > 0 && w.ReorderProb == 0) || (c.CorruptProb > 0 && w.CorruptProb == 0) ||
		((c.DelayCorr > 0 || c.LossCorr > 0 || c.DuplicateCorr > 0) && w.DelayCorr == 0 && w.LossCorr == 0 && w.DuplicateCorr == 0)
}

// setRootShaping puts s as the root qdisc of l, or takes a netem or tbf off when s is nil. A qdisc
// of the same kind is changed in place, keeping its queue; one of another kind goes first, since
// the kernel does not replace a qdisc with one of another kind under the same handle, and so does a
// netem that a change in place would leave with part of the old one.
func setRootShaping(l netlink.Link, s *Shaping) error {
	cur, err := rootQdisc(l)
	if err != nil {
		return err
	}
	if s == nil {
		if cur != nil && (cur.Type() == "netem" || cur.Type() == "tbf") {
			return netlink.QdiscDel(cur)
		}
		return nil
	}
	q, err := s.BuildQdisc(l.Attrs().Index)
	if err != nil {
		return err
	}
	if cur != nil && (cur.Type() != q.Type() || cur.Attrs().Handle != q.Attrs().Handle || staleNetem(cur, q)) {
		if err := netlink.QdiscDel(cur); err != nil {
			return fmt.Errorf("failed to remove %s: %w", cur.Type(), err)
		}
	}
	if err := replaceQdisc(q); err != nil {
		return fmt.Errorf("failed to set %s: %w", q.Type(), err)
	}
	return nil
}

// ShapeHostEnd shapes the traffic that leaves the node end name towards its pod, the direction its
// peer declares: the line rate lineRate ("" for none) and over it the shaping s (nil for none), for
// frames of the link's MTU mtu. The node end is the daemon's, so it is put back on every pass; the
// alias saves the work when nothing moved.
func ShapeHostEnd(name, lineRate string, s *Shaping, mtu int) error {
	l, err := netlink.LinkByName(name)
	if err != nil {
		return err
	}
	// A node end that carries nothing is told by its alias alone, as most are: listing the qdiscs of
	// one dumps those of the whole node.
	want := shapingAlias(lineRate, s, mtu)
	if l.Attrs().Alias == want && ((lineRate == "" && s == nil) || treeIs(l, lineRate, s)) {
		return nil
	}
	if err := setShaping(l, lineRate, s, mtu); err != nil {
		return fmt.Errorf("node end %s: %w", name, err)
	}
	return netlink.LinkSetAlias(l, want)
}

// HostEndShapedWith says whether the node end name carries the shaping s, as ShapeHostEnd left it,
// with whatever line rate.
func HostEndShapedWith(name string, s *Shaping) bool {
	l, err := netlink.LinkByName(name)
	if err != nil {
		return false
	}
	d, lineRate, ok := carriedOf(l.Attrs().Alias)
	return ok && d == digest(s.String()) && treeIs(l, lineRate, s)
}

// HostEndCarriesLineRate says whether the node end name carries the line rate lineRate, as
// ShapeHostEnd left it.
func HostEndCarriesLineRate(name, lineRate string) bool {
	l, err := netlink.LinkByName(name)
	if err != nil {
		return false
	}
	_, carried, ok := carriedOf(l.Attrs().Alias)
	if !ok || carried != lineRate {
		return false
	}
	root, err := rootQdisc(l)
	return err == nil && (lineRate == "") != isCable(root)
}

func qdiscKind(s *Shaping) string {
	if s.Qdisc == "" {
		return "netem"
	}
	return s.Qdisc
}
