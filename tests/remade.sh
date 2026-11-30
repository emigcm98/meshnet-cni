#!/bin/bash
# An interface deleted inside a running pod is made again at once, on a link within a node, on one
# across nodes and on an uplink, and its row in the Topology's status takes the new interface's index
# in the same pass. r1 and r2 share worker A, r3 sits on worker B, and r1 has an uplink on the node
# interface given; each of r1's ends, and r3's, is deleted in its pod in turn, and must be back with its
# address, the row up with the new index, within a few seconds, not at the minute's resync.
# Usage: tests/remade.sh [worker-a] [worker-b] [uplink-parent]; KUBECTL_CONTEXT picks the cluster.
A=${1:-meshnet-worker}; B=${2:-meshnet-worker2}; PARENT=${3:-eth0}
K="kubectl ${KUBECTL_CONTEXT:+--context $KUBECTL_CONTEXT}"
NS=remade
WITHIN=5
checks=0
fails=0

pod() { # name node
cat <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $1, namespace: $NS}
spec:
  nodeName: $2
  terminationGracePeriodSeconds: 0
  containers:
  - name: pod
    image: alpine:3.24.2
    command: ["/bin/sh", "-c", "sleep infinity"]
    securityContext: {capabilities: {add: ["NET_ADMIN"]}}
YAML
}

topologies() {
cat <<YAML
apiVersion: networkop.co.uk/v1beta1
kind: Topology
metadata: {name: r1, namespace: $NS}
spec:
  links:
  - {uid: 4921, peer_pod: r2, local_intf: eth1, peer_intf: eth1, local_ip: 10.49.21.1/24}
  - {uid: 4922, peer_pod: r3, local_intf: eth2, peer_intf: eth1, local_ip: 10.49.22.1/24}
  - {uid: 4923, peer_pod: localhost, local_intf: eth3, peer_intf: $PARENT, local_ip: 10.49.23.1/24}
---
apiVersion: networkop.co.uk/v1beta1
kind: Topology
metadata: {name: r2, namespace: $NS}
spec:
  links:
  - {uid: 4921, peer_pod: r1, local_intf: eth1, peer_intf: eth1, local_ip: 10.49.21.2/24}
---
apiVersion: networkop.co.uk/v1beta1
kind: Topology
metadata: {name: r3, namespace: $NS}
spec:
  links:
  - {uid: 4922, peer_pod: r1, local_intf: eth1, peer_intf: eth2, local_ip: 10.49.22.3/24}
YAML
}

check() { # description command...
  local desc=$1; shift
  checks=$((checks + 1))
  if "$@" >/dev/null 2>&1; then echo "[OK ] $desc"; else fails=$((fails + 1)); echo "[FAIL] $desc"; fi
}
field() { $K -n $NS get topology $1 -o jsonpath="{.status.links[?(@.uid==$2)].$3}"; }
index() { $K -n $NS exec $1 -- cat /sys/class/net/$2/ifindex 2>/dev/null; }
same() { [ -n "$1" ] && [ "$1" = "$2" ]; }
up() { cut -d' ' -f1 /proc/uptime; }

# remade deletes interface $2 of pod $1 (link $3) inside the pod and checks it is back, with address
# $4, and its row up with the new index, within WITHIN seconds.
remade() {
  local pod=$1 intf=$2 uid=$3 addr=$4
  local before row t0 back cur remakes
  before=$(index $pod $intf)
  row=$(field $pod $uid ifindex)
  remakes=$(field $pod $uid remakes)
  check "$pod $intf: the row's ifindex is the pod's ($row, $before)" same "$row" "$before"
  t0=$(up)
  $K -n $NS exec $pod -- ip link del $intf
  back=""
  while awk -v t0=$t0 -v now=$(up) -v w=$WITHIN 'BEGIN {exit !(now - t0 < w)}'; do
    cur=$(index $pod $intf)
    if [ -n "$cur" ] && [ "$cur" != "$before" ] && [ "$(field $pod $uid ifindex)" = "$cur" ] && [ "$(field $pod $uid state)" = up ]; then
      back=$cur
      break
    fi
    sleep 0.2
  done
  check "$pod $intf deleted in the pod: back within ${WITHIN}s as ifindex ${back:-none}, its row up with it ($(awk -v t0=$t0 -v now=$(up) 'BEGIN {printf "%.1f", now - t0}')s)" [ -n "$back" ]
  check "$pod $intf has its address $addr again" eval "$K -n $NS exec $pod -- ip -o addr show $intf | grep -q ' $addr '"
  check "$pod $intf: its row counts the remake ($(field $pod $uid remakes), was ${remakes:-none})" [ "$(field $pod $uid remakes)" = "$(( ${remakes:-0} + 1 ))" ]
}

$K delete ns $NS --ignore-not-found --wait=true >/dev/null 2>&1
$K create ns $NS >/dev/null
topologies | $K apply -f - >/dev/null
pod r1 $A | $K apply -f - >/dev/null; pod r2 $A | $K apply -f - >/dev/null; pod r3 $B | $K apply -f - >/dev/null
if ! $K -n $NS wait --timeout=120s --for condition=Ready pod/r1 pod/r2 pod/r3 >/dev/null; then
  echo "[FAIL] the pods did not start"; exit 1
fi
for i in $(seq 1 60); do
  [ "$(field r1 4921 state) $(field r1 4922 state) $(field r1 4923 state) $(field r3 4922 state)" = "up up up up" ] && break
  sleep 1
done
check "r1's links up, over veth, vxlan and macvlan" [ "$(field r1 4921 transport) $(field r1 4922 transport) $(field r1 4923 transport)" = "veth vxlan macvlan" ]

remade r1 eth1 4921 10.49.21.1/24
remade r1 eth2 4922 10.49.22.1/24
remade r1 eth3 4923 10.49.23.1/24
remade r3 eth1 4922 10.49.22.3/24
check "r1 reaches r2 over the remade veth" $K -n $NS exec r1 -- ping -c 2 -W 2 10.49.21.2
check "r1 reaches r3 over the remade vxlan" $K -n $NS exec r1 -- ping -c 2 -W 2 10.49.22.3

$K delete ns $NS --wait=true >/dev/null 2>&1
echo "remade test: $((checks - fails)) of $checks checks passed"
exit $(( fails > 0 ))
