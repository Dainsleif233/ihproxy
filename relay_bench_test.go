package main

import (
	"fmt"
	"io"
	"sort"
	"testing"
	"time"
)

// BenchmarkRelay compares only local small-packet round trips through relay.
// Run on the intended deployment OS: loopback cannot model Internet latency.

// BenchmarkLoginFrameWrite compares sequential framing with a vector submission
// over loopback TCP. Run on the deployment OS to observe platform-specific writes.
func BenchmarkLoginFrameWrite(b *testing.B) {
	handshake := []byte{packetIDHandshake, 0x01, 0x02}
	loginStart := []byte{packetIDLoginStart, 0x03, 0x04}
	for _, batched := range []bool{false, true} {
		name := "sequential"
		if batched {
			name = "vector"
		}
		b.Run(name, func(b *testing.B) {
			writer, reader := tcpPair(b)
			if err := writer.SetNoDelay(true); err != nil {
				b.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, err := io.Copy(io.Discard, reader); done <- err }()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var err error
				if batched {
					err = writePacketPair(writer, handshake, loginStart)
				} else {
					err = writePacket(writer, handshake)
					if err == nil {
						err = writePacket(writer, loginStart)
					}
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			_ = writer.CloseWrite()
			if err := <-done; err != nil {
				b.Fatal(err)
			}
			_ = writer.Close()
			_ = reader.Close()
		})
	}
}

func BenchmarkRelay(b *testing.B) {
	for _, buffer := range []int{0, 128} {
		for _, noDelay := range []bool{false, true} {
			b.Run(fmt.Sprintf("buffer_kb=%d/nodelay=%t", buffer, noDelay), func(b *testing.B) {
				client, front := tcpPair(b)
				back, backend := tcpPair(b)
				cfg := defaultConfig()
				cfg.BufferKB = buffer
				cfg.NoDelay = noDelay
				if err := cfg.normalize(); err != nil {
					b.Fatal(err)
				}
				srv, err := newServer(cfg)
				if err != nil {
					b.Fatal(err)
				}
				srv.optimizeTCP(front)
				srv.optimizeTCP(back)
				for _, c := range []interface{ SetDeadline(time.Time) error }{client, front, back, backend} {
					_ = c.SetDeadline(time.Time{})
				}
				done := make(chan error, 1)
				echo := make(chan error, 1)
				go func() { done <- relay(front, back, time.Second) }()
				go func() { _, err := io.Copy(backend, backend); echo <- err }()
				payload := make([]byte, 32)
				reply := make([]byte, len(payload))
				// Bound sampling memory; the aggregate ns/op still measures every iteration.
				sampleEvery := b.N/100000 + 1
				samples := make([]time.Duration, 0, b.N/sampleEvery+1)
				// Warm up the relay before timing so its initial buffers are excluded.
				if err := writeFull(client, payload); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(client, reply); err != nil {
					b.Fatal(err)
				}
				b.SetBytes(int64(2 * len(payload)))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					start := time.Now()
					if err := writeFull(client, payload); err != nil {
						b.Fatal(err)
					}
					if _, err := io.ReadFull(client, reply); err != nil {
						b.Fatal(err)
					}
					if i%sampleEvery == 0 {
						samples = append(samples, time.Since(start))
					}
				}
				b.StopTimer()
				sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
				if len(samples) > 0 && samples[(len(samples)-1)*50/100] > 0 {
					b.ReportMetric(float64(samples[(len(samples)-1)*50/100].Nanoseconds()), "p50-ns")
					b.ReportMetric(float64(samples[(len(samples)-1)*95/100].Nanoseconds()), "p95-ns")
					b.ReportMetric(float64(samples[(len(samples)-1)*99/100].Nanoseconds()), "p99-ns")
				}
				_ = client.CloseWrite()
				// Echo's read completes after EOF but it must also close its write side.
				select {
				case <-echo:
				case <-time.After(2 * time.Second):
					b.Fatal("echo did not finish")
				}
				_ = backend.CloseWrite()
				select {
				case err := <-done:
					if err != nil {
						b.Fatal(err)
					}
				case <-time.After(2 * time.Second):
					b.Fatal("relay did not finish")
				}
			})
		}
	}
}
