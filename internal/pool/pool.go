// Package pool implements the EveryCast-style backend IP pool shared by the
// Java and Bedrock proxies.
package pool

import (
	"context"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Pool walks a list of backend IP literals in round-robin, measures a TCP
// connect to each one, and keeps the last reachable IP as the dial target.
// The shared probe budget adapts with an asymmetric EWMA: samples faster than
// the budget get 25% weight, slower ones 2.5%.
type Pool struct {
	ips      []string
	port     string
	interval time.Duration
	logf     func(format string, args ...any)
	dial     func(ctx context.Context, network, addr string) (net.Conn, error)

	mu      sync.RWMutex
	current string
	budget  atomic.Int64 // nanoseconds
}

// New returns a pool for ips on port. interval is the delay between probes
// and timeout the initial probe budget. logf may be nil.
func New(ips []string, port uint16, interval, timeout time.Duration, logf func(string, ...any)) *Pool {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	p := &Pool{
		ips:      append([]string(nil), ips...),
		port:     strconv.Itoa(int(port)),
		interval: interval,
		logf:     logf,
	}
	if len(p.ips) > 0 {
		p.current = p.ips[0]
	}
	p.budget.Store(int64(timeout))
	return p
}

// Enabled reports whether the pool has any IPs.
func (p *Pool) Enabled() bool { return p != nil && len(p.ips) > 0 }

// Current returns the last reachable IP, or the first configured IP before
// any probe succeeded. It returns "" for an empty pool.
func (p *Pool) Current() string {
	if p == nil {
		return ""
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.current
}

// Budget returns the current adaptive probe budget.
func (p *Pool) Budget() time.Duration { return time.Duration(p.budget.Load()) }

// Start runs the probe loop in a new goroutine until ctx is done. It does
// nothing for an empty pool.
func (p *Pool) Start(ctx context.Context) {
	if !p.Enabled() {
		return
	}
	go p.run(ctx)
}

func (p *Pool) run(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for idx := 0; ; idx++ {
		p.probe(ctx, p.ips[idx%len(p.ips)])
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *Pool) probe(ctx context.Context, ip string) {
	addr := net.JoinHostPort(ip, p.port)
	budget := time.Duration(p.budget.Load())

	dialCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	dial := p.dial
	if dial == nil {
		var d net.Dialer
		dial = d.DialContext
	}
	start := time.Now()
	conn, err := dial(dialCtx, "tcp", addr)
	if err != nil {
		p.logf("probe %s: %v", addr, err)
		return
	}
	rtt := time.Since(start)
	_ = conn.Close()

	next := nextBudget(budget, rtt)
	p.budget.Store(int64(next))

	p.mu.Lock()
	p.current = ip
	p.mu.Unlock()
	p.logf("probe %s: %v (budget %v)", addr, rtt, next)
}

func nextBudget(budget, rtt time.Duration) time.Duration {
	t, r := budget.Nanoseconds(), rtt.Nanoseconds()
	var next int64
	if r < t {
		next = (3*t + r) / 4
	} else {
		next = (39*t + r) / 40
	}
	if next < int64(time.Millisecond) {
		next = int64(time.Millisecond)
	}
	return time.Duration(next)
}
