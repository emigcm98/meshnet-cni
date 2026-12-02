package meshnet

import (
	"context"
	"net"
	"testing"
	"time"
)

// A metrics port held by another socket is bound once that socket lets it go, and the wait for it
// ends with the daemon.
func TestListenMetricsRetries(t *testing.T) {
	InitLogger()
	defer func(d time.Duration) { metricsRetry = d }(metricsRetry)
	metricsRetry = 20 * time.Millisecond

	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := held.Addr().String()
	got := make(chan net.Listener, 1)
	go func() {
		lis, _ := listenMetrics(context.Background(), addr)
		got <- lis
	}()
	select {
	case lis := <-got:
		t.Fatalf("bound %s while it was held: %v", addr, lis)
	case <-time.After(150 * time.Millisecond):
	}
	held.Close()
	select {
	case lis := <-got:
		if lis == nil {
			t.Fatalf("no listener on %s once it was free", addr)
		}
		lis.Close()
	case <-time.After(2 * time.Second):
		t.Fatalf("did not bind %s once it was free", addr)
	}

	held, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := listenMetrics(ctx, held.Addr().String())
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("bound a held port")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("did not stop with the daemon")
	}
}
