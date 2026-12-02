package wireutil

import (
	"fmt"
	"net"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/safchain/ethtool"
	"github.com/vishvananda/netlink"
)

// DaemonSocket names the abstract unix socket on which the daemon serves the plugin of its node. It
// lives in the node's network namespace, which the daemon shares through hostNetwork and in which the
// runtime runs the plugin, so it needs no file on the host, no port an outgoing connection of the node
// could take from the ephemeral range, and nothing listens on the node's addresses.
const DaemonSocket = "meshnetd"

// ListenDaemon listens on the abstract unix socket name in the caller's network namespace.
func ListenDaemon(name string) (net.Listener, error) {
	return net.Listen("unix", "@"+name)
}

// DaemonTarget is the gRPC target of the abstract unix socket name.
func DaemonTarget(name string) string {
	return "unix-abstract:" + name
}

func SetTxChecksumOff(intfName, nsName string) error {
	var vethNs ns.NetNS
	var err error

	if vethNs, err = ns.GetNS(nsName); err != nil {
		return fmt.Errorf("could not get required ns %s: %v", nsName, err)
	}
	defer vethNs.Close()

	err = vethNs.Do(func(_ ns.NetNS) error {
		etlHndl, err := ethtool.NewEthtool()
		if err != nil {
			return fmt.Errorf("could not open ethtool handle: %v", err)
		}
		defer etlHndl.Close()

		etlConf := map[string]bool{
			"tx-checksum-ipv4":             false,
			"tx-checksum-ipv6":             false,
			"tx-checksum-ip-generic":       false,
			"tx-tcp-segmentation":          false,
			"tx-tcp6-segmentation":         false,
			"tx-checksum-fcoe-crc":         false,
			"tx-checksum-sctp":             false,
			"tx-tcp-ecn-segmentation":      false,
			"tx-tcp-mangleid-segmentation": false,
		}

		err = etlHndl.Change(intfName, etlConf)
		if err != nil {
			return fmt.Errorf("could not set tx checksum on interface %s, ns %s: %v", intfName, nsName, err)
		}
		return nil
	})
	return err
}

// VxlanSource returns the address and the interface the node's VXLAN tunnels start from: the
// interface named by nodeIntf (HOST_INTF) when set, otherwise the one holding nodeIP (HOST_IP).
// The plugin records the address as the pod's src_ip and the daemon compares it with its own,
// so both call this with the same values.
func VxlanSource(nodeIP string, nodeIntf string) (string, string, error) {
	if nodeIntf == "" && nodeIP == "" {
		return "", "", fmt.Errorf("meshnetd provided no HOST_IP address: %s or HOST_INTF: %s", nodeIP, nodeIntf)
	}
	nIP := net.ParseIP(nodeIP)
	if nIP == nil && nodeIntf == "" {
		return "", "", fmt.Errorf("parsing failed for meshnetd provided no HOST_IP address: %s and node HOST_INTF: %s", nodeIP, nodeIntf)
	}
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if nodeIntf != "" && i.Name == nodeIntf {
				return ip.String(), nodeIntf, nil
			}
			if nIP != nil && nIP.Equal(ip) {
				return nodeIP, i.Name, nil
			}
		}
	}
	return "", "", fmt.Errorf("no iface found for address %s", nodeIP)
}

// DefaultRouteInterface returns the interface of the node's default route, or "" without one.
func DefaultRouteInterface() string {
	routes, err := netlink.RouteGet(net.IPv4(1, 1, 1, 1))
	if err != nil || len(routes) == 0 {
		return ""
	}
	l, err := netlink.LinkByIndex(routes[0].LinkIndex)
	if err != nil {
		return ""
	}
	return l.Attrs().Name
}

// vxlanOverhead is what VXLAN over IPv4 adds to a frame: outer IP, UDP and VXLAN headers and the
// inner Ethernet header; over IPv6 the outer IP header is 20 bytes longer.
const (
	vxlanOverhead  = 50
	vxlanOverhead6 = 70
)

// VxlanMTU returns the largest MTU a vxlan over the interface parent carries without fragmenting,
// from a node whose address is nodeIP: what parent carries less the vxlan's headers, as on a
// 1500-byte network when parent is unknown. Larger frames still cross, the node fragmenting the
// outer packet, at the cost of the fragments.
func VxlanMTU(parent, nodeIP string) int {
	overhead := vxlanOverhead
	if ip := net.ParseIP(nodeIP); ip != nil && ip.To4() == nil {
		overhead = vxlanOverhead6
	}
	if parent != "" {
		if l, err := netlink.LinkByName(parent); err == nil && l.Attrs().MTU > overhead {
			return l.Attrs().MTU - overhead
		}
	}
	return 1500 - overhead
}
