package meshnet

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// Each daemon writes its node's vxlan MTU under its own key and leaves the other nodes' keys alone;
// an IPv6 node's vxlan carries 20 bytes less.
func TestPublishVxlanMTU(t *testing.T) {
	InitLogger()
	t.Setenv("POD_NAMESPACE", "meshnet")
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: vxlanMTUConfigMap, Namespace: "meshnet"}, Data: map[string]string{"w9": "8950"}}
	client := fake.NewClientset(cm)
	read := func() map[string]string {
		got, err := client.CoreV1().ConfigMaps("meshnet").Get(context.Background(), vxlanMTUConfigMap, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("reading the ConfigMap: %v", err)
		}
		return got.Data
	}
	(&Meshnet{kClient: client, nodeName: "w1", nodeIP: "10.0.0.1"}).publishVxlanMTU(context.Background())
	(&Meshnet{kClient: client, nodeName: "w2", nodeIP: "fd00::2"}).publishVxlanMTU(context.Background())
	got := read()
	for node, want := range map[string]string{"w1": "1450", "w2": "1430", "w9": "8950"} {
		if got[node] != want {
			t.Errorf("node %s: %q, want %q (data %v)", node, got[node], want, got)
		}
	}
}
