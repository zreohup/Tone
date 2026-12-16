package sip

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestProbeOptionsUDPAndVendorFingerprint(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer pc.Close()

	gotReq := make(chan string, 1)
	go func() {
		buf := make([]byte, 4096)
		n, addr, rErr := pc.ReadFrom(buf)
		if rErr != nil {
			return
		}
		gotReq <- string(buf[:n])
		resp := "SIP/2.0 200 OK\r\n" +
			"User-Agent: Yeastar S100 30.14.0.45\r\n" +
			"Content-Length: 0\r\n\r\n"
		_, _ = pc.WriteTo([]byte(resp), addr)
	}()

	udpAddr := pc.LocalAddr().(*net.UDPAddr)
	res := ProbeOptions(context.Background(), ProbeTarget{
		Host:      "127.0.0.1",
		Port:      udpAddr.Port,
		Transport: "udp",
		Timeout:   2 * time.Second,
	})

	if !res.Reachable || res.Status != "ok" || res.SIPCode != 200 {
		t.Fatalf("unexpected probe result: %+v", res)
	}
	if res.VendorHint != "Yeastar" {
		t.Fatalf("VendorHint = %q, want Yeastar", res.VendorHint)
	}
	if res.RTTMS < 0 {
		t.Fatalf("RTTMS = %d, want >= 0", res.RTTMS)
	}

	reqText := <-gotReq
	if !strings.HasPrefix(reqText, "OPTIONS sip:") || !strings.Contains(reqText, "Max-Forwards: 0\r\n") {
		t.Fatalf("invalid OPTIONS wire request: %q", reqText)
	}
}

func TestProbeOptionsTCPAuthRequired(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 4096)
		_, _ = conn.Read(buf)
		resp := "SIP/2.0 401 Unauthorized\r\n" +
			"Server: FreeSWITCH-mod_sofia/1.10.11\r\n" +
			"Content-Length: 0\r\n\r\n"
		_, _ = conn.Write([]byte(resp))
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	res := ProbeOptions(context.Background(), ProbeTarget{
		Host:      "127.0.0.1",
		Port:      tcpAddr.Port,
		Transport: "tcp",
		Timeout:   2 * time.Second,
	})
	if !res.Reachable || res.Status != "auth_required" || res.SIPCode != 401 {
		t.Fatalf("unexpected tcp probe result: %+v", res)
	}
	if res.VendorHint != "FreeSWITCH" {
		t.Fatalf("VendorHint = %q, want FreeSWITCH", res.VendorHint)
	}
}

func TestProbeOptionsTLSForbidden(t *testing.T) {
	serverCert, pool := generateSelfSignedLoopbackCert(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 4096)
		_, _ = conn.Read(buf)
		resp := "SIP/2.0 403 Forbidden\r\n" +
			"Server: Synway SMG2030\r\n" +
			"Content-Length: 0\r\n\r\n"
		_, _ = conn.Write([]byte(resp))
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	res := ProbeOptions(context.Background(), ProbeTarget{
		Host:      "127.0.0.1",
		Port:      tcpAddr.Port,
		Transport: "tls",
		Timeout:   2 * time.Second,
		TLSConfig: &tls.Config{
			RootCAs:    pool,
			ServerName: "127.0.0.1",
			MinVersion: tls.VersionTLS12,
		},
	})
	if !res.Reachable || res.Status != "forbidden" || res.SIPCode != 403 {
		t.Fatalf("unexpected tls probe result: %+v", res)
	}
	if res.VendorHint != "Synway" {
		t.Fatalf("VendorHint = %q, want Synway", res.VendorHint)
	}
}

func TestProbeOptionsTimeoutAndDialControlBlock(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer pc.Close()

	udpAddr := pc.LocalAddr().(*net.UDPAddr)
	res := ProbeOptions(context.Background(), ProbeTarget{
		Host:      "127.0.0.1",
		Port:      udpAddr.Port,
		Transport: "udp",
		Timeout:   120 * time.Millisecond,
	})
	if res.Reachable || res.Status != "timeout" {
		t.Fatalf("want timeout result, got %+v", res)
	}

	blockedErr := errors.New("ssrf_blocked")
	blockedRes := ProbeOptions(context.Background(), ProbeTarget{
		Host:      "127.0.0.1",
		Port:      udpAddr.Port,
		Transport: "tcp",
		Timeout:   time.Second,
		DialControl: func(network, address string, c syscall.RawConn) error {
			return blockedErr
		},
	})
	if blockedRes.Reachable || !strings.Contains(blockedRes.Detail, "ssrf_blocked") {
		t.Fatalf("want DialControl block, got %+v", blockedRes)
	}
}

func generateSelfSignedLoopbackCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		IsCA:         true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}, pool
}
