// Ported from openconfig/kne, third_party/meshnet/daemon/meshnet/handler_test.go at 5a1676c (Apache 2.0), without the gRPC wire cases.

package meshnet

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	fakeTopology "github.com/emigcm98/meshnet-cni/api/clientset/v1beta1/fake"
	topologyv1 "github.com/emigcm98/meshnet-cni/api/types/v1beta1"
	mpb "github.com/emigcm98/meshnet-cni/daemon/proto/meshnet/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGet_NoLinks(t *testing.T) {
	InitLogger()

	topoNoLinks := &topologyv1.Topology{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dut1",
			Namespace: "default",
		},
		Spec: topologyv1.TopologySpec{
			Links: nil,
		},
		Status: topologyv1.TopologyStatus{
			SrcIP: "/proc/1/ns/net",
		},
	}

	fakeClient, err := fakeTopology.NewSimpleClientset(topoNoLinks)
	if err != nil {
		t.Fatalf("failed to create fake topology clientset: %v", err)
	}
	m := &Meshnet{
		tClient: fakeClient,
	}

	pod, err := m.Get(context.Background(), &mpb.PodQuery{
		Name:   "dut1",
		KubeNs: "default",
	})
	if err != nil {
		t.Fatalf("Get failed for pod without links: %v", err)
	}
	if pod == nil {
		t.Fatalf("expected non-nil pod, got nil")
	}
	if len(pod.Links) != 0 {
		t.Fatalf("expected 0 links, got %d", len(pod.Links))
	}
	if pod.Name != "dut1" {
		t.Fatalf("expected pod name dut1, got %s", pod.Name)
	}
}

func TestGet_WithLinks(t *testing.T) {
	InitLogger()

	topoWithLinks := &topologyv1.Topology{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dut1",
			Namespace: "default",
		},
		Spec: topologyv1.TopologySpec{
			Links: []topologyv1.Link{
				{
					UID:       1,
					LocalIntf: "eth1",
					PeerIntf:  "eth1",
					PeerPod:   "dut2",
					LocalIP:   "10.0.0.1/30",
					PeerIP:    "10.0.0.2/30",
				},
			},
		},
	}

	fakeClient, err := fakeTopology.NewSimpleClientset(topoWithLinks)
	if err != nil {
		t.Fatalf("failed to create fake topology clientset: %v", err)
	}
	m := &Meshnet{
		tClient: fakeClient,
	}

	pod, err := m.Get(context.Background(), &mpb.PodQuery{
		Name:   "dut1",
		KubeNs: "default",
	})
	if err != nil {
		t.Fatalf("Get failed for pod with links: %v", err)
	}
	if pod == nil {
		t.Fatalf("expected non-nil pod, got nil")
	}
	if pod.Links[0].PeerPod != "dut2" || pod.Links[0].LocalIntf != "eth1" {
		t.Fatalf("unexpected link metadata: %+v", pod.Links[0])
	}
}

// A pod without a Topology, as one whose Topology went with its namespace before the pod's DEL, is
// NotFound: nothing to wire, and logged at info by the gRPC interceptor rather than as an error.
func TestGet_NoTopology(t *testing.T) {
	client, err := fakeTopology.NewSimpleClientset()
	if err != nil {
		t.Fatalf("failed to create fake topology clientset: %v", err)
	}
	m := &Meshnet{tClient: client, topoCache: NewTopologyCache()}
	_, err = m.Get(context.Background(), &mpb.PodQuery{Name: "gone", KubeNs: "lab"})
	if st, ok := status.FromError(err); !ok || st.Code() != codes.NotFound {
		t.Fatalf("Get of a pod with no Topology: %v, want NotFound", err)
	}
}

// A pod whose Topology went before its DEL marked it dead has nothing left to mark: the DEL succeeds.
// One whose Topology went before its ADD marked it alive is NotFound, a pod with nothing to wire.
// The rows of a pod's links belong to one sandbox: the ADD of a new one starts without the last one's,
// even when that one's DEL never came, and the ADD of the same one again keeps them.
func TestSetAlive_NewSandboxClearsLinks(t *testing.T) {
	InitLogger()
	topo := createFakePodTopology("r1", "lab", "10.0.0.1", "/var/run/netns/old", []string{"r2"})
	if err := setLinks(topo, []topologyv1.LinkStatus{{UID: 1, LocalIntf: "eth14", PeerPod: "r2", State: topologyv1.LinkUp, IfIndex: 7, Remakes: 2}}); err != nil {
		t.Fatalf("setLinks: %v", err)
	}
	client, err := fakeTopology.NewSimpleClientset(topo)
	if err != nil {
		t.Fatalf("failed to create fake topology clientset: %v", err)
	}
	m := &Meshnet{tClient: client, topoCache: NewTopologyCache()}
	rows := func() int {
		u, err := client.Topology("lab").Unstructured(context.Background(), "r1", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("reading r1: %v", err)
		}
		return len(linksOf(u))
	}
	if _, err := m.SetAlive(context.Background(), &mpb.Pod{Name: "r1", KubeNs: "lab", SrcIp: "10.0.0.1", NetNs: "/var/run/netns/old"}); err != nil {
		t.Fatalf("the same sandbox again: %v", err)
	}
	if n := rows(); n != 1 {
		t.Fatalf("the ADD of the same sandbox again left %d rows, want 1", n)
	}
	if _, err := m.SetAlive(context.Background(), &mpb.Pod{Name: "r1", KubeNs: "lab", SrcIp: "10.0.0.1", NetNs: "/var/run/netns/new"}); err != nil {
		t.Fatalf("a new sandbox: %v", err)
	}
	if n := rows(); n != 0 {
		t.Fatalf("the ADD of a new sandbox left %d rows of the last one", n)
	}
}

func TestSetAlive_NoTopology(t *testing.T) {
	InitLogger()
	client, err := fakeTopology.NewSimpleClientset()
	if err != nil {
		t.Fatalf("failed to create fake topology clientset: %v", err)
	}
	m := &Meshnet{tClient: client, topoCache: NewTopologyCache()}
	resp, err := m.SetAlive(context.Background(), &mpb.Pod{Name: "gone", KubeNs: "lab"})
	if err != nil || !resp.Response {
		t.Errorf("marking dead a pod with no Topology: %v, %v; want success", resp, err)
	}
	_, err = m.SetAlive(context.Background(), &mpb.Pod{Name: "gone", KubeNs: "lab", SrcIp: "10.0.0.1", NetNs: "/var/run/netns/x"})
	if st, ok := status.FromError(err); !ok || st.Code() != codes.NotFound {
		t.Errorf("marking alive a pod with no Topology: %v, want NotFound", err)
	}
}
