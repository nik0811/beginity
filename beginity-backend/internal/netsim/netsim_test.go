package netsim

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"
)

func sink(t *testing.T) (addr string, got chan int64) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got = make(chan int64, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				n, _ := io.Copy(io.Discard, c)
				c.Write([]byte{1})
				c.Close()
				got <- n
			}()
		}
	}()
	return ln.Addr().String(), got
}

func echo(t *testing.T) string {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go io.Copy(c, c)
		}
	}()
	return ln.Addr().String()
}

// Calibration: the emulator must actually impose the configured link, or every
// "4G" result built on it would be meaningless.
func TestBandwidthCap(t *testing.T) {
	addr, got := sink(t)
	px, err := Listen("127.0.0.1:0", addr, Profile{UpKbps: 8000, DownKbps: 8000}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	c, _ := net.Dial("tcp", px.Addr())
	payload := bytes.Repeat([]byte{7}, 2<<20) // 2 MiB at 8 Mbps ≈ 2.1 s
	start := time.Now()
	c.Write(payload)
	c.(*net.TCPConn).CloseWrite()
	n := <-got
	el := time.Since(start)
	mbps := float64(n*8) / el.Seconds() / 1e6
	t.Logf("sent %d bytes in %s = %.2f Mbps (target 8)", n, el, mbps)
	if n != int64(len(payload)) || mbps > 8.8 || mbps < 6.5 {
		t.Fatalf("bandwidth cap off: %.2f Mbps", mbps)
	}
}

func TestLatency(t *testing.T) {
	px, _ := Listen("127.0.0.1:0", echo(t), Profile{RTT: 120 * time.Millisecond}, 1)
	defer px.Close()
	c, _ := net.Dial("tcp", px.Addr())
	defer c.Close()
	buf := make([]byte, 1)
	var total time.Duration
	for i := 0; i < 5; i++ {
		s := time.Now()
		c.Write([]byte{1})
		io.ReadFull(c, buf)
		total += time.Since(s)
	}
	avg := total / 5
	t.Logf("avg RTT %s (target 120ms)", avg)
	if avg < 115*time.Millisecond || avg > 160*time.Millisecond {
		t.Fatalf("rtt off: %s", avg)
	}
}

func TestBlackoutKillsAndRefuses(t *testing.T) {
	px, _ := Listen("127.0.0.1:0", echo(t), Profile{}, 1)
	defer px.Close()
	c, _ := net.Dial("tcp", px.Addr())
	c.Write([]byte{1})
	io.ReadFull(c, make([]byte, 1))
	px.Blackout(300 * time.Millisecond)
	c.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection survived blackout")
	}
	c2, err := net.Dial("tcp", px.Addr())
	if err == nil {
		c2.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		c2.Write([]byte{1})
		if _, err := c2.Read(make([]byte, 1)); err == nil {
			t.Fatal("new connection accepted during blackout")
		}
	}
	time.Sleep(350 * time.Millisecond)
	c3, _ := net.Dial("tcp", px.Addr())
	defer c3.Close()
	c3.Write([]byte{1})
	c3.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := io.ReadFull(c3, make([]byte, 1)); err != nil {
		t.Fatalf("link did not recover: %v", err)
	}
	if s := px.Stats(); s.Blackouts != 1 || s.Refused < 1 {
		t.Fatalf("stats %+v", s)
	}
}

func TestLossSlowsThroughput(t *testing.T) {
	addr, got := sink(t)
	px, _ := Listen("127.0.0.1:0", addr, Profile{RTT: 40 * time.Millisecond, UpKbps: 20000, Loss: 0.03}, 3)
	defer px.Close()
	c, _ := net.Dial("tcp", px.Addr())
	start := time.Now()
	c.Write(bytes.Repeat([]byte{1}, 2<<20))
	c.(*net.TCPConn).CloseWrite()
	<-got
	el := time.Since(start)
	mbps := 2 * 8 * 1.048576 / el.Seconds()
	t.Logf("3%% loss: %.2f Mbps on a 20 Mbps link, %d stalls", mbps, px.Stats().Stalls)
	if px.Stats().Stalls == 0 || mbps > 15 {
		t.Fatalf("loss had no effect")
	}
}
