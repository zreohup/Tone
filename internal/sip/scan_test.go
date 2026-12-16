package sip

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestScanLANGatewaysDiscoversResponder(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer pc.Close()

	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, rErr := pc.ReadFrom(buf)
			if rErr != nil {
				return
			}
			if n == 0 {
				continue
			}
			resp := "SIP/2.0 200 OK\r\nUser-Agent: Dinstar DAG2000-16S\r\nContent-Length: 0\r\n\r\n"
			_, _ = pc.WriteTo([]byte(resp), addr)
		}
	}()

	port := pc.LocalAddr().(*net.UDPAddr).Port
	start := time.Now()
	hits, err := ScanLANGateways(context.Background(), ScanRequest{
		CIDR:           "127.0.0.1/32",
		Ports:          []int{port},
		Concurrency:    8,
		PerHostTimeout: 300 * time.Millisecond,
		MaxDuration:    2 * time.Second,
		AllowLoopback:  true,
	})
	if err != nil {
		t.Fatalf("ScanLANGateways: %v", err)
	}
	if time.Since(start) >= 2800*time.Millisecond {
		t.Fatalf("scan exceeded 2.8s budget: %v", time.Since(start))
	}
	if len(hits) != 1 {
		t.Fatalf("got %d hits, want 1: %+v", len(hits), hits)
	}
	if hits[0].IP != "127.0.0.1" || hits[0].Port != port || hits[0].VendorHint != "Dinstar" {
		t.Fatalf("unexpected hit: %+v", hits[0])
	}
}

func TestScanLANGatewaysRejectsUnsafeCIDRs(t *testing.T) {
	badCIDRs := []string{
		"8.8.8.0/24",       // public
		"169.254.169.0/24", // link-local metadata
		"10.0.0.0/16",      // wider than /24
		"127.0.0.1/32",     // loopback rejected when AllowLoopback=false
		"not-a-cidr",
	}
	for _, cidr := range badCIDRs {
		_, err := ScanLANGateways(context.Background(), ScanRequest{
			CIDR:          cidr,
			AllowLoopback: false,
		})
		if !errors.Is(err, ErrInvalidScanCIDR) {
			t.Fatalf("CIDR %q: got err %v, want ErrInvalidScanCIDR", cidr, err)
		}
	}
}
