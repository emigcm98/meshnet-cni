package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/containernetworking/cni/pkg/skel"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	mpb "github.com/emigcm98/meshnet-cni/daemon/proto/meshnet/v1beta1"
	"github.com/emigcm98/meshnet-cni/utils/wireutil"
)

// fakeDaemon answers the plugin's two calls: Get with pod, SetAlive with setAlive's error.
type fakeDaemon struct {
	mpb.UnimplementedLocalServer
	pod      *mpb.Pod
	setAlive error

	mu     sync.Mutex
	marked []*mpb.Pod
}

func (d *fakeDaemon) Get(_ context.Context, q *mpb.PodQuery) (*mpb.Pod, error) {
	if d.pod == nil || q.Name != d.pod.Name || q.KubeNs != d.pod.KubeNs {
		return nil, status.Errorf(codes.NotFound, "pod %s/%s has no topology", q.KubeNs, q.Name)
	}
	return proto.Clone(d.pod).(*mpb.Pod), nil
}

func (d *fakeDaemon) SetAlive(_ context.Context, p *mpb.Pod) (*mpb.BoolResponse, error) {
	d.mu.Lock()
	d.marked = append(d.marked, proto.Clone(p).(*mpb.Pod))
	d.mu.Unlock()
	if d.setAlive != nil {
		return nil, d.setAlive
	}
	return &mpb.BoolResponse{Response: true}, nil
}

func (d *fakeDaemon) marks() []*mpb.Pod {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.marked
}

// socketName is an abstract socket of this test's own, so runs in parallel never meet.
func socketName(what string) string {
	return fmt.Sprintf("meshnet-test-%s-%d-%d", what, os.Getpid(), time.Now().UnixNano())
}

// serve starts d on an abstract socket as the daemon listens on its own, and points the plugin at it.
func serve(t *testing.T, d *fakeDaemon) {
	t.Helper()
	name := socketName("daemon")
	lis, err := wireutil.ListenDaemon(name)
	if err != nil {
		t.Fatalf("listen on @%s: %v", name, err)
	}
	s := grpc.NewServer()
	mpb.RegisterLocalServer(s, d)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	point(t, wireutil.DaemonTarget(name))
}

func point(t *testing.T, target string) {
	prev := localDaemon
	localDaemon = target
	t.Cleanup(func() { localDaemon = prev })
}

func cniArgs(container string) *skel.CmdArgs {
	return &skel.CmdArgs{
		ContainerID: container,
		Netns:       "/nonexistent/netns/" + container,
		IfName:      "eth0",
		Args:        "K8S_POD_NAMESPACE=lab;K8S_POD_NAME=r1;K8S_POD_INFRA_CONTAINER_ID=" + container,
		StdinData:   []byte(`{"cniVersion":"0.3.1","name":"kindnet","type":"meshnet"}`),
	}
}

// The ADD reaches the daemon over its abstract socket and registers the pod's sandbox.
func TestAddRegistersPod(t *testing.T) {
	d := &fakeDaemon{pod: &mpb.Pod{Name: "r1", KubeNs: "lab", NodeIp: "127.0.0.1"}}
	serve(t, d)
	if err := cmdAdd(cniArgs("c1")); err != nil {
		t.Fatalf("ADD failed: %v", err)
	}
	m := d.marks()
	if len(m) != 1 || m[0].NetNs != "/nonexistent/netns/c1" || m[0].ContainerId != "c1" || m[0].SrcIp != "127.0.0.1" {
		t.Fatalf("the ADD marked %v, want the sandbox c1 alive on 127.0.0.1", m)
	}
}

// A DEL succeeds even when marking the pod dead fails, so the chain goes on to the IPAM plugin:
// containerd takes an error that says "not found" as done, and the pod's address would stay taken.
func TestDelSucceedsWhenMarkingFails(t *testing.T) {
	for _, markErr := range []error{
		status.Error(codes.Unknown, `topologies.networkop.co.uk "r1" not found`),
		status.Error(codes.Unavailable, "the daemon went"),
	} {
		d := &fakeDaemon{pod: &mpb.Pod{Name: "r1", KubeNs: "lab", ContainerId: "c1", NetNs: "/var/run/netns/c1"}, setAlive: markErr}
		serve(t, d)
		if err := cmdDel(cniArgs("c1")); err != nil {
			t.Errorf("DEL failed with marking failing as %v: %v", markErr, err)
		}
		if m := d.marks(); len(m) != 1 || m[0].NetNs != "" || m[0].ContainerId != "" {
			t.Errorf("the DEL marked %v, want the pod dead", m)
		}
	}
}

// A DEL for a sandbox that is not the pod's current one, or of a pod without a Topology, or with no
// daemon at all, succeeds and marks nothing.
func TestDelWithNothingToMark(t *testing.T) {
	d := &fakeDaemon{pod: &mpb.Pod{Name: "r1", KubeNs: "lab", ContainerId: "c2", NetNs: "/var/run/netns/c2"}}
	serve(t, d)
	if err := cmdDel(cniArgs("c1")); err != nil || len(d.marks()) != 0 {
		t.Errorf("a DEL of an old sandbox: %v, marked %v", err, d.marks())
	}
	serve(t, &fakeDaemon{})
	if err := cmdDel(cniArgs("c1")); err != nil {
		t.Errorf("a DEL of a pod without a Topology: %v", err)
	}
	point(t, wireutil.DaemonTarget(socketName("nobody")))
	if err := cmdDel(cniArgs("c1")); err != nil {
		t.Errorf("a DEL without a daemon: %v", err)
	}
}

// No daemon on the socket is Unavailable, which the ADD waits on rather than taking the pod as one
// with nothing to wire.
func TestNoDaemonIsUnavailable(t *testing.T) {
	conn, err := grpc.Dial(wireutil.DaemonTarget(socketName("nobody")), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = mpb.NewLocalClient(conn).Get(ctx, &mpb.PodQuery{Name: "r1", KubeNs: "lab"})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("Get without a daemon: %v, want Unavailable", err)
	}
}
