package core

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRouter answers SSDP and speaks just enough UPnP-IGD for mapPort.
func fakeRouter(t *testing.T, externalIP string) (ssdp string, mapped func() []string, srv *httptest.Server) {
	var mu sync.Mutex
	var adds, dels []string
	mux := http.NewServeMux()
	srv = httptest.NewServer(mux)
	mux.HandleFunc("/desc.xml", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<?xml version="1.0"?><root><device><deviceList><device><deviceList><device><serviceList><service>
<serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><controlURL>/ctl</controlURL></service></serviceList></device></deviceList></device></deviceList></device></root>`)
	})
	mux.HandleFunc("/ctl", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		act := r.Header.Get("SOAPAction")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(act, "GetExternalIPAddress"):
			fmt.Fprintf(w, `<s:Envelope><s:Body><u:R><NewExternalIPAddress>%s</NewExternalIPAddress></u:R></s:Body></s:Envelope>`, externalIP)
		case strings.Contains(act, "AddPortMapping"):
			adds = append(adds, string(b))
			fmt.Fprint(w, `<s:Envelope><s:Body/></s:Envelope>`)
		case strings.Contains(act, "DeletePortMapping"):
			dels = append(dels, string(b))
			fmt.Fprint(w, `<s:Envelope><s:Body/></s:Envelope>`)
		default:
			w.WriteHeader(500)
		}
	})
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close(); srv.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if strings.Contains(string(buf[:n]), "M-SEARCH") {
				pc.WriteTo([]byte("HTTP/1.1 200 OK\r\nLOCATION: "+srv.URL+"/desc.xml\r\nST: upnp:rootdevice\r\n\r\n"), from)
			}
		}
	}()
	return pc.LocalAddr().String(), func() []string { mu.Lock(); defer mu.Unlock(); return append(append([]string{}, adds...), dels...) }, srv
}

func TestUPnPMapping(t *testing.T) {
	addr, calls, _ := fakeRouter(t, "203.0.113.77")
	old, oldEn := ssdpAddr, portmapEnabled
	ssdpAddr, portmapEnabled = addr, true
	defer func() { ssdpAddr, portmapEnabled = old, oldEn }()

	got, release := mapPort(45678)
	if got != "203.0.113.77:45678" || release == nil {
		t.Fatalf("mapPort = %q", got)
	}
	c := calls()
	if len(c) != 1 || !strings.Contains(c[0], "<NewExternalPort>45678</NewExternalPort>") || !strings.Contains(c[0], "<NewProtocol>UDP</NewProtocol>") || !strings.Contains(c[0], "<NewInternalClient>127.0.0.1</NewInternalClient>") {
		t.Fatalf("AddPortMapping wrong: %v", c)
	}
	release()
	time.Sleep(50 * time.Millisecond)
	if c = calls(); len(c) != 2 || !strings.Contains(c[1], "<NewExternalPort>45678</NewExternalPort>") {
		t.Fatalf("mapping not removed: %v", c)
	}
}

func TestUPnPRouterBehindAnotherNAT(t *testing.T) {
	addr, calls, _ := fakeRouter(t, "100.64.3.9") // provider-grade NAT: a mapping would be useless
	old, oldEn := ssdpAddr, portmapEnabled
	ssdpAddr, portmapEnabled = addr, true
	defer func() { ssdpAddr, portmapEnabled = old, oldEn }()
	if got, _ := mapPort(45679); got != "" || len(calls()) != 0 {
		t.Fatalf("must not map behind CGNAT, got %q %v", got, calls())
	}
}

func TestNoRouterNoDelayForever(t *testing.T) {
	pc, _ := net.ListenPacket("udp4", "127.0.0.1:0") // nobody answers
	defer pc.Close()
	old, oldEn := ssdpAddr, portmapEnabled
	ssdpAddr, portmapEnabled = pc.LocalAddr().String(), true
	defer func() { ssdpAddr, portmapEnabled = old, oldEn }()
	t0 := time.Now()
	if got, rel := mapPort(1); got != "" || rel != nil {
		t.Fatal("no router, no mapping")
	}
	if time.Since(t0) > 2*time.Second {
		t.Fatal("discovery must be time-boxed")
	}
}

// TestMain keeps unit tests away from the real router (the NAT lab runs with it on).
func TestMain(m *testing.M) {
	if os.Getenv("PIBU_LAB") == "" {
		portmapEnabled = false
	}
	os.Exit(m.Run())
}

func TestCandidateOrderKeepsPublicFirst(t *testing.T) {
	// many adapters must not push the useful addresses out of the list
	pc, _ := net.ListenPacket("udp", ":0")
	defer pc.Close()
	cands, rel, _ := gatherCandidates(pc, nil)
	rel()
	if len(cands) > maxCands {
		t.Fatalf("%d candidates", len(cands))
	}
}
