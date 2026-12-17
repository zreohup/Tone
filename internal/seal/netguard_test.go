package seal

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestNetPolicyCheckAddrCloudVsOnPrem(t *testing.T) {
	cloud := DefaultNetPolicy("cloud")
	onprem := DefaultNetPolicy("onprem")

	cases := []struct {
		name         string
		ip           string
		port         uint16
		cloudAllow   bool
		onpremAllow  bool
		wantCloudErr error
	}{
		{"loopback-v4", "127.0.0.1", 443, false, true, ErrSSRFBlocked},
		{"loopback-v6", "::1", 443, false, true, ErrSSRFBlocked},
		{"mapped-loopback-v6", "::ffff:127.0.0.1", 443, false, true, ErrSSRFBlocked},
		{"aws-metadata", "169.254.169.254", 80, false, false, ErrSSRFBlocked},
		{"mapped-metadata-v6", "::ffff:169.254.169.254", 443, false, false, ErrSSRFBlocked},
		{"link-local-v6", "fe80::1", 443, false, false, ErrSSRFBlocked},
		{"rfc1918-10", "10.0.0.12", 8000, false, true, ErrSSRFBlocked},
		{"rfc1918-172", "172.16.5.9", 8001, false, true, ErrSSRFBlocked},
		{"rfc1918-192", "192.168.1.50", 8002, false, true, ErrSSRFBlocked},
		{"mapped-rfc1918-v6", "::ffff:192.168.1.50", 443, false, true, ErrSSRFBlocked},
		{"cgnat", "100.64.1.20", 8000, false, true, ErrSSRFBlocked},
		{"ula-v6", "fd12:3456::1", 443, false, true, ErrSSRFBlocked},
		{"public-v4", "8.8.8.8", 443, true, true, nil},
		{"public-v6", "2606:4700:4700::1111", 443, true, true, nil},
		{"blocked-port-8081", "8.8.8.8", 8081, false, false, ErrPortBlocked},
		{"blocked-port-18080", "192.168.1.10", 18080, false, false, ErrPortBlocked},
		{"blocked-port-5432", "127.0.0.1", 5432, false, false, ErrPortBlocked},
		{"blocked-port-6379", "10.0.0.2", 6379, false, false, ErrPortBlocked},
		{"blocked-port-17830", "127.0.0.1", 17830, false, false, ErrPortBlocked},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := netip.MustParseAddr(tc.ip)
			cErr := cloud.CheckAddr(addr, tc.port)
			if tc.cloudAllow && cErr != nil {
				t.Fatalf("cloud expected allow for %s:%d, got %v", tc.ip, tc.port, cErr)
			}
			if !tc.cloudAllow {
				if cErr == nil {
					t.Fatalf("cloud expected block for %s:%d", tc.ip, tc.port)
				}
				if tc.wantCloudErr != nil && !errors.Is(cErr, tc.wantCloudErr) {
					t.Fatalf("cloud err = %v, want %v", cErr, tc.wantCloudErr)
				}
			}

			oErr := onprem.CheckAddr(addr, tc.port)
			if tc.onpremAllow && oErr != nil {
				t.Fatalf("onprem expected allow for %s:%d, got %v", tc.ip, tc.port, oErr)
			}
			if !tc.onpremAllow && oErr == nil {
				t.Fatalf("onprem expected block for %s:%d", tc.ip, tc.port)
			}
		})
	}
}

func TestNetPolicyCheckURLSchemes(t *testing.T) {
	cloud := DefaultNetPolicy("cloud")
	onprem := DefaultNetPolicy("onprem")

	if err := cloud.CheckURL("http://api.example.com/v1"); !errors.Is(err, ErrSchemeBlocked) {
		t.Fatalf("cloud http err = %v, want ErrSchemeBlocked", err)
	}
	if err := cloud.CheckURL("https://localhost/v1"); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("cloud localhost err = %v, want ErrSSRFBlocked", err)
	}
	if err := cloud.CheckURL("https://api.example.com/v1"); err != nil {
		t.Fatalf("cloud https public err = %v", err)
	}
	if err := onprem.CheckURL("http://127.0.0.1:8000/v1"); err != nil {
		t.Fatalf("onprem strata local err = %v", err)
	}
	if err := onprem.CheckURL("http://127.0.0.1:17830/v1"); !errors.Is(err, ErrPortBlocked) {
		t.Fatalf("onprem port 17830 err = %v, want ErrPortBlocked", err)
	}
}

func TestSafeHTTPClientDialTimeSSRFAndRedirectIsolation(t *testing.T) {
	var seenAuthOnTarget string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same-redir":
			http.Redirect(w, r, "/target", http.StatusFound)
		case "/cross-redir":
			http.Redirect(w, r, "https://example.com/steal", http.StatusFound)
		case "/target":
			seenAuthOnTarget = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	// Cloud client must block dialing loopback at connect time (defeating DNS Rebinding).
	cloudClient := DefaultNetPolicy("cloud").SafeHTTPClient(2 * time.Second)
	if _, err := cloudClient.Get(srv.URL + "/target"); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("cloud SafeHTTPClient loopback err = %v, want ErrSSRFBlocked", err)
	}

	// OnPrem client allows loopback on ephemeral port, strips Authorization on same-origin redirect,
	// and blocks cross-origin redirects.
	onpremClient := DefaultNetPolicy("onprem").SafeHTTPClient(2 * time.Second)
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/same-redir", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer top-secret")
	resp, err := onpremClient.Do(req)
	if err != nil {
		t.Fatalf("onprem same-origin redirect failed: %v", err)
	}
	resp.Body.Close()
	if seenAuthOnTarget != "" {
		t.Fatalf("Authorization header leaked across redirect: %q", seenAuthOnTarget)
	}

	reqCross, err := http.NewRequest(http.MethodGet, srv.URL+"/cross-redir", nil)
	if err != nil {
		t.Fatalf("NewRequest cross: %v", err)
	}
	reqCross.Header.Set("Authorization", "Bearer top-secret")
	if _, err := onpremClient.Do(reqCross); !errors.Is(err, ErrCrossOriginRedirect) {
		t.Fatalf("cross-origin redirect err = %v, want ErrCrossOriginRedirect", err)
	}
}

func TestNetPolicyCheckLocalOmniURLAndDialControl(t *testing.T) {
	onprem := DefaultNetPolicy("onprem")
	cloud := DefaultNetPolicy("cloud")

	allowOnPrem := []string{
		"http://127.0.0.1:8007/v1",
		"ws://127.0.0.1:8007/v1/realtime",
		"http://[::1]:8007/v1",
		"http://10.0.0.12:8007/v1",
		"ws://172.16.5.9:8007/v1/realtime",
		"http://192.168.1.50:8000/v1",
		"http://100.64.1.20:8007/v1",
		"http://[fd12:3456::1]:8007/v1",
		"http://localhost:8007/v1",
		"ws://local-omni:8007/v1/realtime",
		"http://omni-gpu.internal:8007/v1",
	}
	for _, raw := range allowOnPrem {
		if err := onprem.CheckLocalOmniURL(raw); err != nil {
			t.Fatalf("onprem CheckLocalOmniURL(%q) expected allow, got %v", raw, err)
		}
	}

	blockOnPrem := []struct {
		url     string
		wantErr error
	}{
		{"http://8.8.8.8:8007/v1", ErrSSRFBlocked},
		{"https://1.1.1.1/v1", ErrSSRFBlocked},
		{"wss://[2606:4700:4700::1111]/v1/realtime", ErrSSRFBlocked},
		{"https://api.openai.com/v1", ErrSSRFBlocked},
		{"wss://dashscope.aliyuncs.com/v1/realtime", ErrSSRFBlocked},
		{"http://169.254.169.254:8007/latest/meta-data", ErrSSRFBlocked},
		{"http://[::ffff:8.8.8.8]:8007/v1", ErrSSRFBlocked},
		{"http://127.0.0.1:8081/v1", ErrPortBlocked},
		{"http://127.0.0.1:18080/v1", ErrPortBlocked},
		{"http://10.0.0.2:5432/v1", ErrPortBlocked},
		{"http://192.168.1.10:6379/v1", ErrPortBlocked},
		{"http://127.0.0.1:17830/v1", ErrPortBlocked},
		{"ftp://127.0.0.1:8007/v1", ErrSchemeBlocked},
	}
	for _, tc := range blockOnPrem {
		err := onprem.CheckLocalOmniURL(tc.url)
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("onprem CheckLocalOmniURL(%q) err = %v, want %v", tc.url, err, tc.wantErr)
		}
	}

	// Cloud edition requires https/wss and blocks loopback/private/metadata/protected ports.
	if err := cloud.CheckLocalOmniURL("https://omni.example.com/v1"); err != nil {
		t.Fatalf("cloud https public err = %v", err)
	}
	if err := cloud.CheckLocalOmniURL("wss://omni.example.com/v1/realtime"); err != nil {
		t.Fatalf("cloud wss public err = %v", err)
	}
	for _, tc := range []struct {
		url     string
		wantErr error
	}{
		{"http://omni.example.com/v1", ErrSchemeBlocked},
		{"ws://omni.example.com/v1/realtime", ErrSchemeBlocked},
		{"https://127.0.0.1:8007/v1", ErrSSRFBlocked},
		{"https://10.0.0.12:8007/v1", ErrSSRFBlocked},
		{"https://169.254.169.254/v1", ErrSSRFBlocked},
		{"https://localhost:8007/v1", ErrSSRFBlocked},
		{"https://omni.example.com:8081/v1", ErrPortBlocked},
		{"https://omni.example.com:17830/v1", ErrPortBlocked},
	} {
		if err := cloud.CheckLocalOmniURL(tc.url); !errors.Is(err, tc.wantErr) {
			t.Fatalf("cloud CheckLocalOmniURL(%q) err = %v, want %v", tc.url, err, tc.wantErr)
		}
	}

	// DialControl must enforce CheckLocalOmniAddr at socket connect time (anti-DNS-rebinding).
	onpremCtrl := onprem.LocalOmniDialControl()
	if err := onpremCtrl("tcp4", "10.0.0.5:8007", nil); err != nil {
		t.Fatalf("onprem LocalOmniDialControl private IP failed: %v", err)
	}
	if err := onpremCtrl("tcp4", "8.8.8.8:443", nil); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("onprem LocalOmniDialControl public IP err = %v, want ErrSSRFBlocked", err)
	}
	if err := onpremCtrl("tcp4", "127.0.0.1:5432", nil); !errors.Is(err, ErrPortBlocked) {
		t.Fatalf("onprem LocalOmniDialControl blocked port err = %v, want ErrPortBlocked", err)
	}

	cloudCtrl := cloud.LocalOmniDialControl()
	if err := cloudCtrl("tcp4", "127.0.0.1:8007", nil); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("cloud LocalOmniDialControl loopback err = %v, want ErrSSRFBlocked", err)
	}
	if err := cloudCtrl("tcp4", "8.8.8.8:443", nil); err != nil {
		t.Fatalf("cloud LocalOmniDialControl public IP failed: %v", err)
	}

	// SafeLocalOmniClient allows loopback in onprem and blocks loopback in cloud.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	onpremOmniClient := onprem.SafeLocalOmniClient(2 * time.Second)
	resp, err := onpremOmniClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("onprem SafeLocalOmniClient loopback failed: %v", err)
	}
	resp.Body.Close()

	cloudOmniClient := cloud.SafeLocalOmniClient(2 * time.Second)
	if _, err := cloudOmniClient.Get(srv.URL); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("cloud SafeLocalOmniClient loopback err = %v, want ErrSSRFBlocked", err)
	}
}
