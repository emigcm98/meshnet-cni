# KubeNDT Meshnet

[![DOI](https://zenodo.org/badge/DOI/10.5281/zenodo.24797879.svg)](https://doi.org/10.5281/zenodo.24797879)

**KubeNDT Meshnet** is the CNI plugin that wires the links of [KubeNDT](https://github.com/emigcm98/kubendt)'s network topologies in Kubernetes: point-to-point links between pods, a veth pair within a node and a VXLAN tunnel between nodes, and uplinks to external networks through macvlan. Every pod keeps its first interface from the cluster's primary CNI; meshnet chains itself after it and only adds interfaces to pods that have a `Topology` resource.

It is a fork of the archived [networkop/meshnet-cni](https://github.com/networkop/meshnet-cni) (BSD 3-Clause, Michael Kashin), with pieces ported from the fork inside [openconfig/kne](https://github.com/openconfig/kne/tree/main/third_party/meshnet) (Apache 2.0), each attributed in its file and in `NOTICE`. On top of the original it rewires a link when a pod moves to another node, keeps a neighbour's interfaces while a pod is away, declares each interface's addresses, MAC, MTU, queue length and offloads, shapes each direction of a link with netem and a line rate, and publishes the state of every link in its `Topology`, as events and as metrics. The CNI binary, the NetworkAttachmentDefinition and the CRD keep their original names, so topologies written for the original work unchanged.

## How it works

The `meshnet` binary is a chained CNI plugin: when a pod with a `Topology` starts, it tells the local `meshnetd` the pod's network namespace and node address, then waits up to 30 s for the pod's interfaces. It reaches the daemon over gRPC on the abstract unix socket `@meshnetd` in the node's network namespace, which the daemon shares through `hostNetwork`, so nothing listens on the node's addresses for it. Its DEL succeeds even when it cannot tell the daemon, since a DEL that fails stops the chain before the IPAM plugin and the pod's address stays taken; the daemon clears a pod whose network namespace went on its own. `meshnetd` runs on every node and watches the `Topology` resources; it reconciles a local pod when the pod or one of its peers changes and once a minute, creating what is missing and replacing what is of the wrong kind, so a pod that moves to another node, or a link deleted by hand, is rewired without a restart. It also follows the deletion of every node end, so an interface deleted inside a running pod, or its node end deleted on the node, is made again at once, within a node as across nodes, and its row in the status takes the new interface's index in the same pass; an uplink, which has no node end, is looked for in its pod every second, entering the pod's netns only for the look so as never to hold it, and is back within one. A pass that fails is tried again after 250 ms and then at twice the wait each time, up to 16 s, before it is left to the minute's pass, since what failed may be gone by then and the pod is waiting for its interfaces. Each end of a link in a pod is a veth whose other end stays on the node, named `mn<hash>`; the daemon joins the node ends of a link with tc redirects when both pods are on one node, and through a vxlan of the node (`mx<hash>`) when they are not; a direction whose shaping drops, duplicates, reorders or corrupts packets, or caps its slots, also gets a segmenting hop, the veth pair `ms<hash>` and `mt<hash>` in front of the node end. A pod that goes takes only its own pair: its neighbours keep their interfaces and their configuration, without carrier, until it is back, and their interfaces are the same ones whichever node it comes back on. The carrier a pod sees is set by the daemon on the node end: none while the peer is off or the link is unplugged, the peer's admin state when both are on one node, up across nodes. Node ends are at the largest MTU a veth takes, so the pod ends alone decide the MTU of a link, as with a direct veth. Links added to or removed from a `Topology` are wired or removed on the running pods. What a link declares of an interface (addresses, MAC, MTU, queue length, offloads) is applied when the interface is made and whenever that declaration changes; in between the interface is the workload's, so an address, an MTU or a shut port set by hand inside the pod stays until the `Topology` changes that same property or the pod is recreated. Every interface meshnet wires carries `meshnet/<uid>/<peer>/<digests>` as its alias, the digests being those of the declaration it last applied, and only tagged interfaces are ever deleted, so the workload's own interfaces are safe; likewise the addresses meshnet puts carry their own address protocol (`0x6d`, kernel 5.18 or later; on an older kernel an address dropped from a declaration stays), and only those are ever removed. The error of the last reconcile, if any, is in the pod's `status.plumbing_error`.

`LINK_MTU` on the DaemonSet sets the MTU of links that do not ask for one; without it they get the MTU of the node's interface less the 50 bytes of a vxlan (70 when the node's address is IPv6), 1450 on a 1500 network. That is the largest MTU a link across nodes carries without fragmenting, and each node's daemon publishes its own in the ConfigMap `meshnet-vxlan-mtu` of its namespace, under the node's name, at start and each minute, so a platform can check a lab's MTU before wiring it; a link declared larger is wired all the same and its frames still cross, the node fragmenting the outer packet, at the cost of the fragments and lost where the network between nodes drops them. `LINK_TXQUEUELEN` sets the queue length of link ends that do not ask for one (10000 by default). Every node end steers each flow it receives to one CPU (RPS), since a pod end hands frames to it through the backlog of the CPU its sender runs on, and a sender that moves between CPUs would otherwise have its flow drained by two at once and, on a NIC with a tx queue per CPU, reordered across nodes; `NODE_END_RPS_CPUS` on the DaemonSet picks those CPUs as a list such as `2-5` (all online ones by default, `none` for no steering), and `meshnet_link_rps` tells which node ends have it, since it needs a writable sysfs, which a kind node does not give. The hop to another CPU costs some tens of microseconds of round trip, a ping between pods on virtio workers going from 0.041 to 0.075 ms on one node and from 0.23 to 0.31 ms across, so where that matters more than the order `none` takes the steering off.

## Topology

One `Topology` per pod, in the pod's namespace, listing its links. A link appears in both pods' Topologies with the same `uid`, which is the VXLAN VNI when the link crosses nodes. Each Topology describes its own pod's end: what has no `peer_` in its name is that end's, so r1's `eth1` below gets `12.12.12.1/24`, `2001:db8:12::1/64` and its MAC from r1's Topology, and r2's `eth1` gets its own from r2's; `peer_ip` is informative and meshnet puts it nowhere.

```yaml
apiVersion: networkop.co.uk/v1beta1
kind: Topology
metadata:
  name: r1
spec:
  links:
  - uid: 1
    peer_pod: r2
    local_intf: eth1
    local_ip: 12.12.12.1/24
    peer_intf: eth1
    peer_ip: 12.12.12.2/24
    addresses: ["2001:db8:12::1/64"]
    mac: "02:00:00:00:12:01"
    mtu: 1400
---
apiVersion: networkop.co.uk/v1beta1
kind: Topology
metadata:
  name: r2
spec:
  links:
  - uid: 1
    peer_pod: r1
    local_intf: eth1
    local_ip: 12.12.12.2/24
    peer_intf: eth1
    peer_ip: 12.12.12.1/24
    addresses: ["2001:db8:12::2/64"]
    mac: "02:00:00:00:12:02"
```

A link whose `peer_pod` is `localhost` is a macvlan on the node interface named by `peer_intf`. The `uid` must be unique on a node across namespaces, since the kernel refuses a second VXLAN with a VNI already in use. The rest is optional and describes the local end, from the pod's own `Topology`: `addresses`, a list of either family beyond `local_ip`; `mac`, without which the end is born with a derived one (below); `mtu`, where both ends get the larger of the two requests; `txqueuelen`; `offloads`, the transmit offloads of the end, which keeps the kernel's when absent, all on for a veth as on a NIC, while `false` switches off checksumming and segmentation and `true` switches them on (an uplink's follow its parent NIC as far as the kernel lets a macvlan change them). With them on, a sender hands over frames with partial checksums and up to 64 KB, which a pod's kernel takes as they are; a workload that reads raw frames from its interface, as a software switch does, has to take care of them itself, since across workers frames merged by GRO reach it whatever the sender declares; and `unplugged: true`, the cable pulled, which either end can declare: both pods keep their interfaces administratively up, with their configuration, and lose carrier until it is plugged back, on one node as across nodes. An uplink has no cable to unplug. An end that declares no `mac` is born with one derived from the cluster, its namespace, its pod and its interface: the first six bytes of the SHA-256 of the UID of the `kube-system` namespace, the namespace, the pod and the interface joined by `/`, made unicast and locally administered. A pod made again, on its node or on another, so comes back with the MACs its neighbours hold in their neighbour tables, as a machine that restarts does, and an uplink's MAC is its own on a segment that clusters share. An end that is there never moves to it, only one that is born or drops the `mac` it declared, and a daemon that cannot read that namespace (its ClusterRole in `manifests/base` allows it) leaves the kernel's random MACs and says so in its log. The kernel refuses an uplink the MAC that another macvlan up on the same parent has, which a pod made again on its node meets while the sandbox it had is still there: that pass fails and one of the next makes it. `shaping` is a netem or a tbf for the traffic the local end sends, with tc's units, as in `shaping: {delay: 20ms, jitter: 2ms, loss: 0.5%, rate: 10mbit}` or `shaping: {qdisc: tbf, rate: 10mbit, burst: 32kbit, latency: 50ms}`; the netem fields are `delay`, `jitter`, `delay_correlation`, `loss`, `loss_correlation`, `duplicate`, `corrupt`, `reorder`, `reorder_correlation`, `limit` and `rate`, and three of what tc's netem does beyond them: `distribution`, the shape of the jitter, `normal`, `pareto` or `paretonormal` with iproute2's tables (uniform when absent; it needs a `jitter`); `gemodel`, a Gilbert-Elliott loss in place of `loss` and `loss_correlation`, as in `gemodel: {p: 1%, r: 10%, 1-h: 100%, 1-k: 0%}`, tc's `loss gemodel` with its defaults, `r` 100% less `p`, `1-h` 100% and `1-k` 0%, so `p` alone is a random loss of `p`, and each value but `p` needs the one before it; and `slot`, packets let out in bursts at slots as a radio's or Wi-Fi's MAC does, as in `slot: {min_delay: 1ms, max_delay: 3ms, packets: 10, bytes: 15000}`, tc's `slot` without its distribution form, a slot every `min_delay` to `max_delay` (`min_delay` when absent) letting out up to `packets` packets and `bytes` bytes, no cap when absent. The kernel keeps a netem's distribution across a change, never shows it and cannot take it away, so a netem that enters or leaves one is made again, its queue and counters starting again, and such a netem has a handle of its own (`3:` at the root, `e:` or `f:` under a line rate, as tc shows them); every other change is in place, `gemodel` and `slot` included. It is put on the node end of the other side, so it shapes the link in that direction alone, on one node as across nodes, out of the workload's sight and apart from its own qdiscs; the daemon keeps it there, changes it in place when the declaration changes, and puts it back on a recreated pod's new node end. netem drops, duplicates, reorders and corrupts whole frames, and a frame can hold many TCP segments: a sender with its offloads on hands them over that way, and across workers the receiving node merges segments on the way in. So a shaping with `loss`, `duplicate`, `reorder`, `corrupt` or `gemodel`, or a `slot` capped by `packets` or `bytes`, which netem counts per frame, gets a segmenting hop on the node in front of that node end, a veth pair without segmentation offloads that cuts every frame into its segments, and a TCP stream through `loss: 1%` loses 1 % of its packets one by one rather than the same share in bursts. netem's `limit`, 1000 by default, then counts segments, so a long delay on a fast link may need a larger one. An uplink's shaping goes on its interface in the pod, as part of its declaration, before any segmentation, so there they still act on whole frames. An invalid shaping is reported in `status.plumbing_error` and leaves the last valid one in place, without keeping the link from being wired.

`line_rate` is the speed of the cable for the traffic the local end sends, with tc's units as in `line_rate: 100mbit`, apart from the `shaping` and under it: the daemon puts a tbf of that rate at the root of the node end of the other side, with the shaping, when there is one, as its child, so the traffic meets both and the lower rate wins. A cable is the same both ways when both ends declare the same `line_rate`. Either of the two changes without the other: the line rate in place under a shaping that keeps its queue, the shaping in place over the cable; adding or removing the line rate on an end with a shaping rebuilds the two, so the shaping's queue and counters start again. The tbf's bucket holds 1 ms of the rate and at least two frames of the link's MTU, so from about a gigabit a 64 KB frame goes whole and below it the tbf cuts frames into segments. The queue is the shaping's when there is one, a netem's `limit` (1000 packets by default, which at 1544kbit holds seconds) or a tbf's `latency`; without one it is the line rate's own, 100 ms of the rate and at least 16 frames of 1514 bytes, plus the bucket. A node end without a line rate keeps the tree it had before line rates existed. An uplink's line rate goes on its interface in the pod, under its shaping. An invalid line rate is reported like an invalid shaping and leaves the last valid one in place. `tests/` holds topologies for two, three and five nodes, one with several links between the same pair, and the macvlan case.

## Status, events and metrics

The daemon of a pod's node writes the state of each of its links in `status.links` of its Topology, only when it changes: `state` (`up`; `down`, a port shut on either end; `off`, the peer not running; `unplugged`; `failed`), `transport` (`veth` on one node, `vxlan` across nodes, `macvlan` for an uplink), `node`, `ifindex`, `mac`, `mtu`, `vni`, `error`, `remakes`, `peer_shaping`, `peer_line_rate` and, for an uplink, `shaping` and `line_rate`. `ifindex` is the index of the interface in the pod. `remakes` counts the times the daemon made the end again while the pod ran, as when the interface was deleted inside the pod, and is absent for the end the pod started with, so whoever configured an interface can tell it is a new one, without what it put on it, by comparing the count with the one it saw; a link given another interface or another uid starts a row of its own, and a new sandbox of the pod, whose ADD drops the rows of the last one, starts again. `peer_shaping` is the shaping the peer declares for what it sends, field for field as it declares it, once the node end of this side carries it, so whoever declares a shaping can wait for it by comparing its declaration with `peer_shaping` in the peer's status, as with `mtu`; it is absent while the peer declares none, and an invalid declaration leaves the last valid one there, as on the node end, with the reason in `error`. `peer_line_rate` is the line rate the peer declares for what it sends, as it declares it, once the node end of this side carries it, absent while the peer declares none, and an invalid declaration leaves the last valid one, as with `peer_shaping`. An uplink's own shaping and line rate, which sit on its interface in the pod, are in its `shaping` and `line_rate`. A link that fails is `failed` with its error, and the pod's other links are wired all the same; `status.plumbing_error` gathers the errors of the last pass. `kubectl get topology` shows each pod's node address and the states of its links. The status goes with the pod.

Each change of a link is an event on its Topology: `Wired` (a link made, made again or moved to another transport), `Unwired`, `LinkUp`, `LinkDown` with its cause, and the warning `WiringFailed`, so `kubectl get events --field-selector involvedObject.kind=Topology` is the history of a lab's links.

`meshnetd` serves Prometheus metrics on port 21112 of each node, `/metrics` (`METRICS_PORT` on the DaemonSet moves it, 0 turns it off; a port taken, as by an outgoing connection of the node, is tried again every 30 s, and the wiring never waits for it): `meshnet_link_info` with the state, transport and node of each link end, `meshnet_link_up`, and from the node ends the bytes, packets and drops each pod received and sent on each link, and the packets the link's shaping and line rate dropped (`meshnet_link_*_total`), and `meshnet_link_rps`, 1 when the node end steers each flow to one CPU, read from sysfs, all labelled by namespace, pod, interface, peer and uid. An uplink, which has no node end, has its state alone.

## Install

The manifests create the `meshnet` namespace, the CRD, the RBAC, the ConfigMap of each node's vxlan MTU and a DaemonSet that runs `meshnetd` on every node and drops the `meshnet` binary and its CNI configuration there. The base names the image of its release, set by each release commit, so `manifests/base?ref=vX.Y.Z` deploys that version as it is, the CRD included:

```sh
kubectl apply -k "github.com/emigcm98/meshnet-cni/manifests/base?ref=v1.1.0"
```

To try a commit between releases, apply it and set the image to its `sha-<commit>` (kustomize takes the full commit hash in `ref`):

```sh
kubectl apply -k "github.com/emigcm98/meshnet-cni/manifests/base?ref=<commit>"
kubectl -n meshnet set image ds/meshnet meshnet=ghcr.io/emigcm98/meshnet:sha-<short commit>
```

Images live at `ghcr.io/emigcm98/meshnet`: every merge to `master` publishes `sha-<commit>`, and every `v*` tag publishes its version and `latest`.

## Develop

```sh
make test        # go test ./...
make test-root   # the tests that make network namespaces, as root
make docker      # the image, tagged with the commit
make up          # a local kind cluster of one control plane and two workers
make install     # loads the image into it and applies manifests/overlays/e2e
make e2e         # the three-node topology of tests/3node.yml and pings over its links
make eviction    # tests/eviction.sh: a pod recreated on its peer's worker and back, a ping per step
make live-links  # tests/live-links.sh: links added to and removed from running pods
make off-links   # tests/off-links.sh: neighbours switched off and on, a port shut, the survivor's interfaces kept
make declared    # tests/declared.sh: the interface as declared, a cable unplugged, live changes, the workload's kept
make shaping     # tests/shaping.sh: delay, loss and rate per direction, on one node and across nodes, changed live
make linerate    # tests/linerate.sh: the line rate under the shaping, each changed live without the other, kept across a recreation
make netem       # tests/netem.sh: distribution, gemodel and slot, changed live, under a line rate, across nodes, on an uplink, through restarts
make status      # tests/status.sh: each link's state in its Topology, its events and the metrics
make offloads    # tests/offloads.sh: the kernel's tx offloads by default, off and back live, one TCP stream with and without, loss per packet
make down
```

The gRPC code under `daemon/proto` is generated and committed; `make proto` regenerates it with buf. Daemon logs come from `kubectl logs -n meshnet -l name=meshnet`; the plugin writes to `/var/log/meshnet-cni.log` on each node.

## License

The original is copyright (c) 2018 Michael Kashin and the fork's changes copyright (c) 2026 Emilio García de la Calera Molina, both under the BSD 3-Clause License in `LICENSE`. The parts ported from OpenConfig KNE and the netem request adapted from the netlink library are under the Apache License 2.0 in `LICENSE-APACHE`; `NOTICE` says which.
