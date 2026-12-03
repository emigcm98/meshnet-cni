# Changelog

All notable changes to this project are documented in this file. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the versions follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html). The fork starts from `networkop/meshnet-cni` at d7c306c (May 2023).

## [Unreleased]

## [1.1.0] - 2026-12-03

A line rate and three more netem options for each direction of a link, the daemon reached over a unix socket instead of a TCP port, and the citation files for a DOI.

### Added

- `line_rate` on a link end, the speed of its cable for the traffic it sends, with tc's units: a tbf at the root of the peer's node end with the `shaping` as its child, so the lower rate wins and either one changes without the other; without a shaping its queue holds 100 ms of the rate and at least 16 frames. The receiving end's row says it carries it in `peer_line_rate`, an uplink's in its `line_rate`, and an invalid one keeps the last valid one; the CRD is applied again with the image, or both fields are pruned. A node end without a line rate keeps its tree as it was.
- Three netem options in a link end's `shaping`, with the names of KubeNDT's `tcparams`: `distribution` of the jitter (`normal`, `pareto`, `paretonormal`, with iproute2's tables made in the daemon), `gemodel`, a Gilbert-Elliott loss with tc's defaults, and `slot`, packets let out in bursts, capped by `packets` and `bytes`. `peer_shaping` and an uplink's `shaping` echo them, an invalid one keeps the last valid one, and a `gemodel` or a capped `slot` gets the segmenting hop; the CRD is applied again with the image, or the three are pruned. The daemon now sends every netem itself, as the netlink library did plus the three, so a `slot` or a `gemodel` taken off goes in place; a netem that enters or leaves a distribution is made again, since the kernel keeps its table across a change and cannot take it away. A shaping without them keeps its digest, so nothing is applied again on upgrade.
- `CITATION.cff` and `.zenodo.json`, so GitHub offers a citation of the fork and Zenodo archives each release under a DOI.

### Changed

- The plugin reaches `meshnetd` over the abstract unix socket `@meshnetd` in the node's network namespace, where it used TCP port 51111 on every address of the node, without authentication, a port that an outgoing connection of the node could also take from the ephemeral range and so stop the CNI. `GRPC_PORT` is gone; the plugin never read it. The DaemonSet needs no change for it, and on each node the plugin and the daemon change together.
- The metrics moved from port 51112 to 21112, below the ephemeral range, where a connection of the node had taken it; a port that is taken is tried again every 30 s rather than left without metrics until the daemon restarts.

### Fixed

- The plugin's DEL succeeds when it cannot mark the pod dead: a DEL that failed stopped the chain before the IPAM plugin, and containerd took an error that said "not found" as done, so the pod's address stayed reserved; the stock Meshnet did it to pods deleted with their namespace, and the fork still could when the API server did not answer. The plugin's log says the error of a failed call, where it said `<nil>`.
- A netem shaping changed so that it drops its `rate`, reordering, corruption or correlations now loses them: the kernel kept what a change in place left out, as a dropped rate, so such a netem comes in fresh.
- The text of the Apache License 2.0, which covers the parts ported from KNE's meshnet and the original's files with a Google header, is in `LICENSE-APACHE`, and a `NOTICE` says where each part of the fork comes from; every file with code from KNE says so in a comment, and the ones with a Google header say that the fork changed them; the image carries both files next to `LICENSE`.
- `utils/wireutil/netem.go`, whose netem request is adapted from the netlink library's (Apache 2.0), says so, and `NOTICE` names it with the library's copyright.
- The `meshnet` binary run by hand presents itself as `CNI plugin meshnet`, without the original's `v0.3.0`.

## [1.0.0] - 2026-12-01

The first release of the fork, the CNI that KubeNDT 1.15.0 adopts.

### Added

- The ConfigMap `meshnet-vxlan-mtu` in the daemon's namespace, where each node's daemon publishes under the node's name the largest MTU a link across nodes carries from it without fragmenting, at start and each minute; `manifests/base` creates it and gives the daemon a Role to read and patch only it. Over an IPv6 node address that MTU, and the default MTU of a link, is 20 bytes less than over IPv4.
- `status.links[].remakes`, how many times the daemon made a link's end again while its pod ran, absent for the end the pod started with, so whoever configured the interface can tell it lost that configuration; the CRD is applied again with the image, or it is pruned. The ADD of a new sandbox of a pod drops the rows of the last one, even when its DEL never came.
- `status.links[].peer_shaping`, the shaping the peer declares for what it sends, as it declares it, once the node end of this side carries it, and `status.links[].shaping`, an uplink's own once its interface carries it, so a shaping can be waited for as an MTU is; the CRD is applied again with the image, or the two are pruned.
- `meshnetd` wires the links: a controller watches the Topology resources and reconciles every local pod when it or a peer changes and once a minute, so a link removed by hand or left behind by a moved pod comes back by itself. The reconcile's last error is in `status.plumbing_error`.
- `mtu` per link, optional: both ends get the larger of the two requests, `LINK_MTU` on the daemon when neither asks, and otherwise what a vxlan over the node's interface carries, 1450 on a 1500 network, on one node as across nodes.
- A link declares more of its end, all optional: `addresses` of either family beyond `local_ip`, `mac`, `txqueuelen` and `offloads` (absent keeps the kernel's transmit offloads, `false` switches them off, `true` on). A declaration is applied when the interface is made and, property by property, whenever it changes, on running pods too; what the workload changes by hand in between stays, and meshnet only ever removes the addresses it put there.
- `unplugged` on a link pulls the cable: both pods keep their interfaces administratively up, with their configuration, and lose carrier until it is plugged back, on one node as across nodes. Either end can declare it.
- The state of each link in `status.links` of its pod's Topology (state, transport, node, ifindex, MAC, MTU, VNI, error), written when it changes, and an event on the Topology for each change: `Wired`, `Unwired`, `LinkUp`, `LinkDown` and the warning `WiringFailed`. `kubectl get topology` shows the node address and the links' states.
- Prometheus metrics on port 51112 of each node: each link's state and, from its node end, the bytes, packets and drops its pod received and sent, and the drops of its shaping.
- `shaping` on a link, a netem or a tbf for the traffic the local end sends, kept by the daemon on the node end of the other side: per direction, on one node and across nodes, changed in place when the declaration changes and back on a recreated pod. An uplink's goes on its interface in the pod. Loss, duplication, reordering and corruption act per packet: a frame can hold many TCP segments, so such a shaping gets a segmenting hop on the node, a veth pair without segmentation offloads in front of the node end.
- Links removed from a Topology go from the running pods, and links added are wired, without restarting them. meshnet tags the interfaces it wires (`meshnet/<uid>/<peer>` in their alias) and never deletes one without its tag.
- A pod that goes leaves its neighbours' interfaces in place, with their configuration and without carrier, and they carry again when it is back on any node. On one node a port the workload shuts takes the carrier of its neighbour's too, as a cable does.

### Changed

- The DaemonSet of `manifests/base` names the image of its release, `v1.0.0`, where it named `latest`, which the workflow publishes only with a tag; each release commit sets its own, so the base at a tag deploys that tag's image.
- An interface deleted inside a running pod on a link across nodes, or its node end deleted on the node, is made again at once, as one within a node already was, and an uplink deleted in its pod within a second, where both waited for the minute's pass with their row `up` and the old index meanwhile.
- The daemon answers the plugin's lookup of a pod without a Topology, as one whose Topology went with its namespace before the pod's DEL, as NotFound, logged at info instead of as two errors per pod; a DEL whose Topology goes between that lookup and marking the pod dead succeeds, where it failed and the kubelet ran it again.
- A link end that declares no `mac` is born with one derived from the cluster (the UID of the `kube-system` namespace, which the daemon's ClusterRole now reads), its namespace, its pod and its interface, where it had a random one, so a pod made again on any node keeps its MACs and a neighbour that reaches it through a bridge no longer waits 20 to 35 s for its neighbour table to forget the old one. Ends that are there keep the MAC they have until they are made again, and an uplink gets its MAC before it comes up.
- A pass over a pod that fails is tried again after 250 ms and at twice the wait each time, up to 16 s, where it waited for the next change or the minute's pass.
- Links are made with netlink instead of koko; the link description and the offloads that `offloads: false` switches off come from KNE's meshnet (`wireutil/veth.go`).
- Each end keeps the kernel's transmit offloads unless its link says `offloads: false`, where stock switched off the checksum offload of the veths within a node, which held a TCP stream to what one core could segment and checksum: about five times the throughput on one node.
- The plugin only registers the pod with the daemon and waits up to 30 s for its interfaces, then lets the pod start; the controller and its tests come from KNE's meshnet. `status.skipped` is no longer read.
- A link that fails no longer stops the pass over its pod: it is marked failed and the other links are wired.
- Each end of a link in a pod is a veth whose other end stays on the node, joined to its peer's by tc redirects or a vxlan between nodes, so a pod's interface never changes when its peer moves. A pod gets its interfaces as soon as it starts, whether its peers are up or not. The node ends sit at the largest MTU a veth takes, so the pod ends alone decide a link's MTU.
- The CI's actions are on their current major versions, and `make test-root` uses the user's module cache instead of downloading every module again as root, and runs one package at a time, since they all wire in the host's netns.
- The module is `github.com/emigcm98/meshnet-cni`, built with Go 1.26 and the current Kubernetes client libraries.
- The image is `ghcr.io/emigcm98/meshnet`, published by the Image workflow as `sha-<commit>` on every merge to master and as its tag and `latest` on every `v*` tag.
- The CI checks gofmt and vet before the unit tests, runs the tests that need network namespaces as root, and runs the three-node e2e, the eviction, live links and off links tests on a kind of two workers, with kind 0.33 and kustomize 5.8.

### Fixed

- A flow that leaves a pod through its node end keeps its order across nodes, for some tens of microseconds more of round trip: every node end steers each flow to one CPU (RPS), where before a sender moving between CPUs had its flow drained by two at once and, on a NIC with a tx queue per CPU, reordered, hundreds of times per 10 s of one TCP stream across nodes. `NODE_END_RPS_CPUS` on the DaemonSet picks the CPUs, all online ones by default, and `meshnet_link_rps` tells the node ends that have it, since a read-only sysfs, as on kind, leaves them without.

- A pod recreated on its peer's worker gets its links: an end the peer kept towards the old worker, or one that stands alone, is remade instead of colliding on the rename, so `kubectl delete pod` of a cross-worker pod no longer leaves it stuck. `make eviction` runs in the CI.
- `make install` and `make uninstall` use the kustomize the Makefile installs instead of one expected on the PATH.
- `meshnetd` waits for the primary CNI to leave its configuration instead of exiting when it starts first, stops on SIGTERM so its cleanup runs, and the DaemonSet is Ready only once meshnet is chained into the node's CNI configuration.

### Removed

- The Docker Hub release, the kops overlay, the old entrypoint, the proto generation stage of the image and the material of the original README.
- The gRPC wires (`daemon/grpcwire`, their CRD, overlays, RPCs and docs, and `INTER_NODE_LINK_TYPE`): a userspace datapath measured at 20 Mbit/s and 13 ms where VXLAN gives 10 Gbit/s and 0.23 ms. Without libpcap `meshnetd` is a static binary and the image runs on busybox.
- The `Skip`, `SkipReverse` and `IsSkipped` RPCs, the `Remote` service with its `Update` and `daemon/vxlan`, which nothing calls since each daemon wires its own node's pods.

[Unreleased]: https://github.com/emigcm98/meshnet-cni/compare/v1.1.0...HEAD
[1.1.0]: https://github.com/emigcm98/meshnet-cni/compare/v1.0.0...v1.1.0
[1.0.0]: https://github.com/emigcm98/meshnet-cni/compare/d7c306c...v1.0.0
