package meshnet

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"

	"github.com/emigcm98/meshnet-cni/utils/wireutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// vxlanMTUConfigMap holds, under each node's name, the largest MTU a link across nodes carries from
// that node without fragmenting, so a platform can check a lab's MTU before any lab exists.
const vxlanMTUConfigMap = "meshnet-vxlan-mtu"

// daemonNamespace is the namespace of the daemon's pod, where the ConfigMap is.
func daemonNamespace() string {
	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns
	}
	return "meshnet"
}

// publishVxlanMTU writes the node's value under its own key, which a merge patch of that key alone
// leaves the other nodes' keys as they are; done at start and on each resync, it follows a change of
// the interface's MTU and heals a key someone removed, and a patch that changes nothing writes
// nothing at the API server. It logs only what changes.
func (m *Meshnet) publishVxlanMTU(ctx context.Context) {
	if m.kClient == nil || m.nodeName == "" {
		return
	}
	mtu := wireutil.VxlanMTU(m.nodeIntf, m.nodeIP)
	patch, _ := json.Marshal(map[string]interface{}{"data": map[string]string{m.nodeName: strconv.Itoa(mtu)}})
	ns := daemonNamespace()
	_, err := m.kClient.CoreV1().ConfigMaps(ns).Patch(ctx, vxlanMTUConfigMap, types.MergePatchType, patch, metav1.PatchOptions{})
	said := fmt.Sprintf("%d %v", mtu, err)
	if said == m.vxlanMTUSaid {
		return
	}
	m.vxlanMTUSaid = said
	if err != nil {
		mnetdLogger.Warnf("VXLAN MTU: cannot publish %d for node %s in ConfigMap %s/%s: %v", mtu, m.nodeName, ns, vxlanMTUConfigMap, err)
		return
	}
	mnetdLogger.Infof("VXLAN MTU: node %s carries frames up to %d bytes across nodes without fragmenting, published in ConfigMap %s/%s", m.nodeName, mtu, ns, vxlanMTUConfigMap)
}
