#!/bin/bash
# netem's distribution, gemodel and slot: what a link end declares lands on its peer's node end as tc
# shows it and in the peer's status, changes in place but for entering or leaving a distribution, holds
# under a line rate, across workers and on an uplink, stays through a restart of the daemon and comes
# back on a recreated pod, and an invalid one keeps the last valid one. r1 and r2 share worker A, r3
# sits on worker B; hn-a and hn-b read the node ends' qdiscs from the nodes' network namespaces.
# Usage: tests/netem.sh [worker-a] [worker-b] [uplink-parent]; KUBECTL_CONTEXT picks the cluster.
A=${1:-meshnet-worker}; B=${2:-meshnet-worker2}; PARENT=${3:-eth0}
K="kubectl ${KUBECTL_CONTEXT:+--context $KUBECTL_CONTEXT}"
NS=netem
fails=0

pod() { # name node [hostNetwork]
cat <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $1, namespace: $NS, labels: {test: netem}}
spec:
  nodeName: $2
  hostNetwork: ${3:-false}
  terminationGracePeriodSeconds: 0
  containers:
  - name: pod
    image: nicolaka/netshoot:v0.16
    command: ["/bin/sh", "-c", "sleep infinity"]
YAML
}

topologies() {
cat <<YAML
apiVersion: networkop.co.uk/v1beta1
kind: Topology
metadata: {name: r1, namespace: $NS}
spec:
  links:
  - {uid: 4701, peer_pod: r2, local_intf: eth1, peer_intf: eth1, local_ip: 10.47.1.1/24}
  - {uid: 4702, peer_pod: r3, local_intf: eth2, peer_intf: eth1, local_ip: 10.47.2.1/24}
  - {uid: 4703, peer_pod: localhost, local_intf: eth3, peer_intf: $PARENT, local_ip: 10.47.3.1/24}
---
apiVersion: networkop.co.uk/v1beta1
kind: Topology
metadata: {name: r2, namespace: $NS}
spec:
  links:
  - {uid: 4701, peer_pod: r1, local_intf: eth1, peer_intf: eth1, local_ip: 10.47.1.2/24}
---
apiVersion: networkop.co.uk/v1beta1
kind: Topology
metadata: {name: r3, namespace: $NS}
spec:
  links:
  - {uid: 4702, peer_pod: r1, local_intf: eth1, peer_intf: eth2, local_ip: 10.47.2.3/24}
YAML
}

check() { # description command...
  local desc=$1; shift
  local t0=$(date +%s)
  for i in $(seq 1 30); do
    if "$@" >/dev/null 2>&1; then echo "[OK ] $desc ($(( $(date +%s) - t0 ))s)"; return; fi
    sleep 1
  done
  fails=$((fails + 1)); echo "[FAIL] $desc ($(( $(date +%s) - t0 ))s): last $last"
}
# once is check for what is measured: it runs twice at most.
once() {
  local desc=$1; shift
  if "$@" >/dev/null 2>&1 || "$@" >/dev/null 2>&1; then echo "[OK ] $desc: $last"; return; fi
  fails=$((fails + 1)); echo "[FAIL] $desc: $last"
}
# end is the node end of pod $1's interface for link $2, mn and the FNV-1a of namespace/pod/uid.
end() {
  python3 -c 'import sys
h = 0x811c9dc5
for b in sys.argv[1].encode():
    h = ((h ^ b) * 0x01000193) & 0xffffffff
print("mn%08x" % h)' "$NS/$1/$2"
}
# netem prints the netem line tc shows on interface $2 as seen from pod $1, without its random seed.
netem() { $K -n $NS exec $1 -- tc qdisc show dev $2 2>/dev/null | grep '^qdisc netem' | tr -s ' ' | sed 's/ seed [0-9]*//'; }
# shows passes when that line has every one of $3..., and none of the words after a --.
shows() {
  local from=$1 dev=$2; shift 2; last="$(netem $from $dev)"; [ -n "$last" ] || return 1
  local not=0
  for w in "$@"; do
    if [ "$w" = -- ]; then not=1; continue; fi
    if [ $not = 0 ]; then echo "$last" | grep -qF -- "$w" || return 1; else ! echo "$last" | grep -qF -- "$w" || return 1; fi
  done
}
# snap prints the netem's handle and the packets it sent on interface $2 as seen from pod $1.
snap() {
  $K -n $NS exec $1 -- tc -s qdisc show dev $2 2>/dev/null |
    awk '/^qdisc netem/ { h = $3; n = 1; next } n && /Sent/ { print h, $4; exit }'
}
# in_place passes when the netem on $2 seen from $1 has the handle of the snapshot $3 and has not counted
# from zero again since.
in_place() {
  local now; now=$(snap $1 $2); last="$3 then $now"
  [ -n "$now" ] && [ "${now% *}" = "${3% *}" ] && [ "${now#* }" -ge "${3#* }" ]
}
handle_is() { local now; now=$(snap $1 $2); last="$now"; case "${now% *}" in $3) return 0;; esac; return 1; }
shape() { # topology link-index json-shaping, or null to drop it
  if [ "$3" = null ]; then
    $K -n $NS patch topology $1 --type=json -p "[{\"op\":\"remove\",\"path\":\"/spec/links/$2/shaping\"}]" >/dev/null
  else
    $K -n $NS patch topology $1 --type=json -p "[{\"op\":\"add\",\"path\":\"/spec/links/$2/shaping\",\"value\":$3}]" >/dev/null
  fi
}
line_rate() { # topology link-index rate, or null to drop it
  if [ "$3" = null ]; then
    $K -n $NS patch topology $1 --type=json -p "[{\"op\":\"remove\",\"path\":\"/spec/links/$2/line_rate\"}]" >/dev/null
  else
    $K -n $NS patch topology $1 --type=json -p "[{\"op\":\"add\",\"path\":\"/spec/links/$2/line_rate\",\"value\":\"$3\"}]" >/dev/null
  fi
}
plumbing() { last="$($K -n $NS get topology $1 -o jsonpath='{.status.plumbing_error}')"; echo "$last" | grep -qF -- "$2"; }
# carries passes when the row of link $2 in the status of $1 has in its field $4 (peer_shaping when
# absent) the shaping $3 (JSON), or none for null.
carries() {
  last=$($K -n $NS get topology $1 -o jsonpath="{.status.links[?(@.uid==$2)].${4:-peer_shaping}}")
  python3 -c 'import json, sys; g, w = sys.argv[1:]; sys.exit((json.loads(g) if g else None) != json.loads(w))' "$last" "$3"
}
# rtts prints the round trips in ms of $3 pings from pod $1 to $2, one every 5 ms.
rtts() { $K -n $NS exec $1 -- ping -c $3 -i 0.005 -W 1 $2 2>/dev/null | sed -n 's/.*time=\([0-9.]*\) ms/\1/p'; }
# share passes when the share of $4 pings from $1 to $2 whose round trip satisfies the awk condition $3 on r
# sits between $5 and $6.
share() {
  last=$(rtts $1 $2 $4 | awk -v n=$4 "{ r = \$1; if ($3) k++ } END { printf \"%.3f of %d\", k / n, NR }")
  awk -v s="${last%% *}" -v lo=$5 -v hi=$6 'BEGIN { exit !(s >= lo && s <= hi) }'
}
# lost passes when ping from $1 to $2, $3 times, loses between $4 and $5 percent.
lost() {
  last=$($K -n $NS exec $1 -- ping -c $3 -i 0.005 -W 1 -q $2 2>/dev/null | sed -n 's/.* \([0-9.]*\)% packet loss.*/\1/p')
  [ -n "$last" ] && awk -v l="$last" -v lo=$4 -v hi=$5 'BEGIN { exit !(l >= lo && l <= hi) }'
}
rtt_in() { last=$($K -n $NS exec $1 -- ping -c 5 -W 2 $2 2>/dev/null | sed -n 's|.*= [0-9.]*/\([0-9.]*\)/.*|\1|p'); [ -n "$last" ] && awk -v r="$last" -v lo=$3 -v hi=$4 'BEGIN { exit !(r >= lo && r <= hi) }'; }
start() {
  if ! { pod "$@" | $K apply -f - >/dev/null && $K -n $NS wait --timeout=120s --for condition=Ready pod/$1 >/dev/null; }; then
    fails=$((fails + 1)); echo "[FAIL] $1 did not start on $2"
  fi
}

$K delete ns $NS --ignore-not-found --wait=true >/dev/null 2>&1
$K create ns $NS >/dev/null
topologies | $K apply -f - >/dev/null
start hn-a $A true; start hn-b $B true
start r1 $A; start r2 $A; start r3 $B
E2=$(end r2 4701); E1=$(end r1 4702)
check "the links carry" eval 'rtt_in r1 10.47.1.2 0 10 && rtt_in r1 10.47.2.3 0 10'

GE='{"delay": "10ms", "gemodel": {"p": "1%", "r": "10%"}}'
shape r1 0 "$GE"
check "gemodel: r2's node end shows r1's, with tc's defaults" shows hn-a $E2 "netem 1:" "delay 10ms" "loss gemodel p 1% r 10% 1-h 100% 1-k 0%" -- slot
check "gemodel: r2's status echoes it as declared" carries r2 4701 "$GE"
rtt_in r1 10.47.1.2 0 100 >/dev/null; s=$(snap hn-a $E2)
shape r1 0 '{"delay": "10ms", "loss": "1%"}'
check "gemodel to loss: tc shows loss 1% alone" shows hn-a $E2 "loss 1%" -- gemodel
check "gemodel to loss: in place" in_place hn-a $E2 "$s"
s=$(snap hn-a $E2)
shape r1 0 '{"delay": "10ms", "slot": {"min_delay": "2ms", "max_delay": "4ms", "packets": 5, "bytes": 6000}}'
check "loss to slot: tc shows the slot, and no loss" shows hn-a $E2 "slot 2ms 4ms packets 5 bytes 6000" -- loss
check "loss to slot: in place" in_place hn-a $E2 "$s"
check "slot: r2's status echoes it" carries r2 4701 '{"delay": "10ms", "slot": {"min_delay": "2ms", "max_delay": "4ms", "packets": 5, "bytes": 6000}}'
s=$(snap hn-a $E2)
shape r1 0 '{"delay": "10ms"}'
check "slot to none: tc shows the delay alone" shows hn-a $E2 "delay 10ms" -- slot loss
check "slot to none: in place" in_place hn-a $E2 "$s"

shape r1 0 '{"delay": "20ms", "jitter": "5ms", "distribution": "normal"}'
check "normal: the netem made again under 3:" handle_is hn-a $E2 "3:"
check "normal: r2's status echoes it" carries r2 4701 '{"delay": "20ms", "jitter": "5ms", "distribution": "normal"}'
once "normal: about a third of the round trips beyond the 5 ms jitter" share r1 10.47.1.2 "r < 14.8 || r > 25.6" 400 0.18 0.45
s=$(snap hn-a $E2)
shape r1 0 '{"delay": "20ms", "jitter": "5ms", "distribution": "pareto"}'
check "normal to pareto: r2's status echoes it" carries r2 4701 '{"delay": "20ms", "jitter": "5ms", "distribution": "pareto"}'
check "normal to pareto: in place" in_place hn-a $E2 "$s"
once "pareto: none under 16 ms, a tail over 30 ms" eval 'share r1 10.47.1.2 "r < 16" 400 0 0.01 && share r1 10.47.1.2 "r > 30.5" 400 0.01 0.08'
shape r1 0 '{"delay": "20ms", "jitter": "5ms"}'
check "pareto to uniform: the netem made again under 1:" handle_is hn-a $E2 "1:"
once "uniform again: the round trips within the jitter" share r1 10.47.1.2 "r < 14.8 || r > 25.6" 400 0 0.02

line_rate r1 0 1gbit
shape r1 0 "$GE"
check "under a line rate: the gemodel under the cable" shows hn-a $E2 "parent 2:1" "loss gemodel p 1% r 10%"
check "under a line rate: r2's status echoes it" carries r2 4701 "$GE"
shape r1 0 '{"delay": "10ms", "jitter": "2ms", "distribution": "paretonormal"}'
check "under a line rate: a distribution under e: or f:" handle_is hn-a $E2 "[ef]:"
s=$(snap hn-a $E2)
shape r1 0 '{"delay": "10ms", "jitter": "2ms", "distribution": "normal", "slot": {"min_delay": "1ms"}}'
check "under a line rate: another distribution and a slot, in place" eval 'shows hn-a $E2 "slot 1ms 1ms" && in_place hn-a $E2 "$s"'
shape r1 0 null; line_rate r1 0 null
check "shaping and line rate dropped: no netem" eval '[ -z "$(netem hn-a $E2)" ]'

GE2='{"gemodel": {"p": "2%", "r": "20%"}}'
shape r3 0 "$GE2"
check "across workers: r1's node end shows r3's gemodel" shows hn-a $E1 "loss gemodel p 2% r 20%"
check "across workers: r1's status echoes it" carries r1 4702 "$GE2"
once "across workers: about 9% of r3's replies lost" lost r1 10.47.2.3 2000 4 15
shape r3 0 '{"slot": {"min_delay": "20ms"}}'
check "across workers: r3's replies wait for a slot of 20 ms" rtt_in r1 10.47.2.3 15 30
shape r3 0 null

shape r1 0 "$GE"
check "before the daemon's restart: the gemodel on r2's node end" shows hn-a $E2 "loss gemodel p 1% r 10%"
rtt_in r1 10.47.1.2 0 100 >/dev/null; s=$(snap hn-a $E2); line=$(netem hn-a $E2)
$K -n meshnet delete pod --field-selector spec.nodeName=$A -l name=meshnet --wait=true >/dev/null 2>&1
$K -n meshnet rollout status ds/meshnet --timeout=120s >/dev/null 2>&1
sleep 5
check "after the daemon's restart: the netem untouched" eval 'in_place hn-a $E2 "$s" && [ "$(netem hn-a $E2)" = "$line" ]'
check "after the daemon's restart: r2's status still echoes it" carries r2 4701 "$GE"
$K -n $NS delete pod r2 --wait=true >/dev/null 2>&1
start r2 $A
check "r2 recreated: its new node end gets the gemodel back" shows hn-a $E2 "loss gemodel p 1% r 10%"
check "r2 recreated: its status echoes it" carries r2 4701 "$GE"

for bad in '{"delay": "10ms", "distribution": "normal"}|a distribution needs a jitter' \
  '{"delay": "10ms", "jitter": "2ms", "distribution": "gamma"}|distribution "gamma"' \
  '{"loss": "1%", "gemodel": {"p": "1%"}}|gemodel takes the place of loss' \
  '{"gemodel": {"p": "150%"}}|is not a percentage' \
  '{"slot": {"min_delay": "5ms", "max_delay": "2ms"}}|is under its min_delay'; do
  shape r1 0 "${bad%|*}"
  check "invalid, ${bad#*|}: r2's plumbing error says so" plumbing r2 "${bad#*|}"
  check "invalid, ${bad#*|}: the last valid one stays, on the node end and in the status" eval 'carries r2 4701 "$GE" && shows hn-a $E2 "loss gemodel p 1% r 10%"'
done
shape r1 0 null
check "dropped: no netem on r2's node end, no echo, no error" eval '[ -z "$(netem hn-a $E2)" ] && carries r2 4701 null && ! plumbing r2 gemodel'

UP='{"delay": "5ms", "gemodel": {"p": "1%", "r": "10%"}, "slot": {"min_delay": "2ms"}}'
shape r1 2 "$UP"
check "uplink: its interface shows the gemodel and the slot" shows r1 eth3 "netem 1:" "loss gemodel p 1% r 10%" "slot 2ms 2ms"
check "uplink: its own status row echoes it" carries r1 4703 "$UP" shaping
shape r1 2 '{"delay": "5ms", "jitter": "1ms", "distribution": "pareto"}'
check "uplink: a distribution under 3:, without the gemodel and the slot" eval 'handle_is r1 eth3 "3:" && shows r1 eth3 "delay 5ms 1ms" -- gemodel slot'
shape r1 2 null
check "uplink: dropped" eval '[ -z "$(netem r1 eth3)" ] && carries r1 4703 null shaping'

$K delete ns $NS --wait=true >/dev/null 2>&1
echo "netem test: $fails failed"
exit $(( fails > 0 ))
