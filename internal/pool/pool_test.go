package pool

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestNextBudgetIsAsymmetric(t *testing.T) {
	if got := nextBudget(100*time.Millisecond, 20*time.Millisecond); got != 80*time.Millisecond {
		t.Fatalf("fast sample: %v", got)
	}
	if got := nextBudget(100*time.Millisecond, 500*time.Millisecond); got != 110*time.Millisecond {
		t.Fatalf("slow sample: %v", got)
	}
	if got := nextBudget(time.Millisecond, 0); got != time.Millisecond {
		t.Fatalf("floor: %v", got)
	}
}

func TestPoolSwitchesToReachableIP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	port := uint16(ln.Addr().(*net.TCPAddr).Port)

	// The first IP always fails through a stubbed dialer.
	p := New([]string{"192.0.2.1", "127.0.0.1"}, port, 10*time.Millisecond, 200*time.Millisecond, nil)
	var d net.Dialer
	p.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if host, _, _ := net.SplitHostPort(addr); host == "192.0.2.1" {
			return nil, &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
		}
		return d.DialContext(ctx, network, addr)
	}
	if got := p.Current(); got != "192.0.2.1" {
		t.Fatalf("initial current = %q", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for p.Current() != "127.0.0.1" {
		if time.Now().After(deadline) {
			t.Fatalf("pool never switched, current %q", p.Current())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEmptyPool(t *testing.T) {
	p := New(nil, 1, time.Second, time.Second, nil)
	if p.Enabled() || p.Current() != "" {
		t.Fatal("empty pool reports an IP")
	}
	p.Start(context.Background())
}
