#!/bin/bash
# The line rate of a link: what each end declares it sends goes at that speed to its peer, on one node
# and across nodes, under the shaping, so the lower rate wins; each of the two changes without the
# other, a recreated pod gets it back, an invalid one keeps the last valid one, and the status of the
# receiving end says which line rate its node end carries. r1 and r2 share worker A, r3 sits on worker
# B. Usage: tests/linerate.sh [worker-a] [worker-b]; KUBECTL_CONTEXT picks the cluster. The uids are
# the VXLAN VNIs, unique per node.
A=${1:-meshnet-worker}; B=${2:-meshnet-worker2}
K="kubectl ${KUBECTL_CONTEXT:+--context $KUBECTL_CONTEXT}"
NS=linerate
fails=0

pod() { # name node
cat <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $1, namespace: $NS, labels: {test: linerate}}
spec:
  nodeName: $2
  terminationGracePeriodSeconds: 0
  containers:
  - name: pod
    image: nicolaka/netshoot:v0.16
    command: ["/bin/sh", "-c", "iperf3 -s -D && sleep infinity"]
YAML
}

topologies() {
cat <<YAML
apiVersion: networkop.co.uk/v1beta1
kind: Topology
metadata: {name: r1, namespace: $NS}
spec:
  links:
  - {uid: 4951, peer_pod: r2, local_intf: eth1, peer_intf: eth1, local_ip: 10.49.51.1/24, line_rate: 10mbit}
  - {uid: 4952, peer_pod: r3, local_intf: eth2, peer_intf: eth1, local_ip: 10.49.52.1/24, line_rate: 10mbit}
---
apiVersion: networkop.co.uk/v1beta1
kind: Topology
metadata: {name: r2, namespace: $NS}
spec:
  links:
  - {uid: 4951, peer_pod: r1, local_intf: eth1, peer_intf: eth1, local_ip: 10.49.51.2/24}
---
apiVersion: networkop.co.uk/v1beta1
kind: Topology
metadata: {name: r3, namespace: $NS}
spec:
  links:
  - {uid: 4952, peer_pod: r1, local_intf: eth1, peer_intf: eth2, local_ip: 10.49.52.3/24}
YAML
}

check() { # description command...
  local desc=$1; shift
  local t0=$(date +%s)
  for i in $(seq 1 20); do
    if "$@" >/dev/null 2>&1; then echo "[OK ] $desc ($(( $(date +%s) - t0 ))s)"; return; fi
    sleep 1
  done
  fails=$((fails + 1)); echo "[FAIL] $desc ($(( $(date +%s) - t0 ))s): last $last"
}
# mbps prints the Mbit/s a three-second TCP transfer from pod $1 to $2 reaches.
mbps() {
  $K -n $NS exec $1 -- iperf3 -c $2 -t 3 -J 2>/dev/null |
    python3 -c 'import json, sys; print("%.2f" % (json.load(sys.stdin)["end"]["sum_received"]["bits_per_second"] / 1e6))' 2>/dev/null
}
# mbps_in passes when that rate sits between $3 and $4 Mbit/s.
mbps_in() { local r; r=$(mbps $1 $2); last="$r Mbit/s"; [ -n "$r" ] && awk -v r="$r" -v lo="$3" -v hi="$4" 'BEGIN { exit !(r >= lo && r <= hi) }'; }
rtt() { $K -n $NS exec $1 -- ping -c 3 -W 2 $2 2>/dev/null | sed -n 's|.*= [0-9.]*/\([0-9.]*\)/.*|\1|p'; }
rtt_in() { local r; r=$(rtt $1 $2); last="$r ms"; [ -n "$r" ] && awk -v r="$r" -v lo="$3" -v hi="$4" 'BEGIN { exit !(r >= lo && r <= hi) }'; }
set_field() { # topology link-index field json, or null to drop it
  if [ "$4" = null ]; then
    $K -n $NS patch topology $1 --type=json -p "[{\"op\":\"remove\",\"path\":\"/spec/links/$2/$3\"}]" >/dev/null
  else
    $K -n $NS patch topology $1 --type=json -p "[{\"op\":\"add\",\"path\":\"/spec/links/$2/$3\",\"value\":$4}]" >/dev/null
  fi
}
plumbing() { last="$($K -n $NS get topology $1 -o jsonpath='{.status.plumbing_error}')"; echo "$last" | grep -q "$2"; }
row_error() { $K -n $NS get topology $1 -o jsonpath="{.status.links[?(@.uid==$2)].error}" | grep -q "$3"; }
# carries passes when link $2 in the status of $1 says its node end carries the line rate $3, "" for none.
carries() { last="$($K -n $NS get topology $1 -o jsonpath="{.status.links[?(@.uid==$2)].peer_line_rate}")"; [ "$last" = "$3" ]; }
start() {
  if ! { pod $1 $2 | $K apply -f - >/dev/null && $K -n $NS wait --timeout=120s --for condition=Ready pod/$1 >/dev/null; }; then
    fails=$((fails + 1)); echo "[FAIL] $1 did not start on $2"
  fi
}

$K delete ns $NS --ignore-not-found --wait=true >/dev/null 2>&1
$K create ns $NS >/dev/null
topologies | $K apply -f - >/dev/null
start r1 $A; start r2 $A; start r3 $B

check "on one node: what r1 sends goes at its 10 Mbit/s" mbps_in r1 10.49.51.2 8.5 10.5
check "the other way, which declares none, is not limited" mbps_in r2 10.49.51.1 100 1000000
check "across workers: what r1 sends goes at its 10 Mbit/s" mbps_in r1 10.49.52.3 8.5 10.5
check "status: r2 and r3 carry r1's 10mbit, r1 carries none" eval 'carries r2 4951 10mbit && carries r3 4952 10mbit && carries r1 4951 ""'

set_field r1 0 shaping '{"delay": "20ms"}'
check "a shaping over the cable: its 20 ms delay" rtt_in r1 10.49.51.2 19 40
check "and the cable's 10 Mbit/s under it" mbps_in r1 10.49.51.2 8.5 10.5
set_field r1 0 shaping '{"rate": "2mbit"}'
check "a shaping slower than the cable wins: 2 Mbit/s" mbps_in r1 10.49.51.2 1.6 2.2
set_field r1 0 shaping '{"delay": "20ms"}'
set_field r1 0 line_rate '"20mbit"'
check "the cable changed live to 20 Mbit/s" mbps_in r1 10.49.51.2 17 21
check "and the shaping's 20 ms kept" rtt_in r1 10.49.51.2 19 40
check "status: r2 carries r1's new 20mbit" carries r2 4951 20mbit
set_field r1 0 shaping null
check "the shaping dropped: no delay" rtt_in r1 10.49.51.2 0 5
check "and the cable's 20 Mbit/s kept" mbps_in r1 10.49.51.2 17 21

$K -n $NS delete pod r2 --wait=true >/dev/null 2>&1
start r2 $A
check "r2 recreated gets its node end's line rate again" mbps_in r1 10.49.51.2 17 21
check "status: the new r2 carries r1's 20mbit" carries r2 4951 20mbit

set_field r1 0 line_rate '"1bit"'
check "an invalid line rate is r2's plumbing error and its row's" eval 'plumbing r2 "too low a rate" && row_error r2 4951 "line rate from r1"'
check "and the link keeps the last valid one, 20 Mbit/s" mbps_in r1 10.49.51.2 17 21
check "status: r2 still carries r1's last valid 20mbit" carries r2 4951 20mbit
set_field r1 0 line_rate null
set_field r1 1 line_rate null
check "the line rate dropped on one node: not limited, the error gone" eval 'mbps_in r1 10.49.51.2 100 1000000 && ! plumbing r2 "line rate"'
check "dropped across workers too" mbps_in r1 10.49.52.3 100 1000000
check "status: neither node end carries a line rate" eval 'carries r2 4951 "" && carries r3 4952 ""'

$K delete ns $NS --wait=true >/dev/null 2>&1
echo "linerate test: $fails failed"
exit $(( fails > 0 ))
