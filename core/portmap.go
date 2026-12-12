package core

import (
	"encoding/xml"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// UPnP port mapping.
//
// Most home routers can be asked (UPnP-IGD) to forward an outside UDP port to a device in
// the house. A mapped port needs no hole punching and works with peers behind any kind of NAT,
// so it is the first address we offer. Where the router does not speak UPnP, nothing happens.

var (
	ssdpAddr       = "239.255.255.250:1900" // tests point this at a fake router
	portmapEnabled = true
)

type igd struct {
	control string // control URL
	service string // service type, e.g. urn:schemas-upnp-org:service:WANIPConnection:1
	local   string // our address as the router sees it
}

type upnpService struct {
	Type    string `xml:"serviceType"`
	Control string `xml:"controlURL"`
}

type upnpDevice struct {
	Services []upnpService `xml:"serviceList>service"`
	Devices  []upnpDevice  `xml:"deviceList>device"`
}

type upnpRoot struct {
	URLBase string     `xml:"URLBase"`
	Device  upnpDevice `xml:"device"`
}

func (d upnpDevice) find() (upnpService, bool) {
	for _, s := range d.Services {
		if strings.Contains(s.Type, "WANIPConnection") || strings.Contains(s.Type, "WANPPPConnection") {
			return s, true
		}
	}
	for _, c := range d.Devices {
		if s, ok := c.find(); ok {
			return s, true
		}
	}
	return upnpService{}, false
}

var locationRe = regexp.MustCompile(`(?im)^location:\s*(\S+)`)

// findIGD looks for the router on the local network.
func findIGD(wait time.Duration) *igd {
	pc, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return nil
	}
	defer pc.Close()
	dst, err := net.ResolveUDPAddr("udp4", ssdpAddr)
	if err != nil {
		return nil
	}
	for _, st := range []string{"urn:schemas-upnp-org:device:InternetGatewayDevice:1", "urn:schemas-upnp-org:device:InternetGatewayDevice:2"} {
		q := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: " + st + "\r\n\r\n"
		pc.WriteTo([]byte(q), dst)
	}
	end := time.Now().Add(wait)
	buf := make([]byte, 2048)
	tried := map[string]bool{}
	for time.Now().Before(end) {
		pc.SetReadDeadline(end)
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			return nil
		}
		m := locationRe.FindStringSubmatch(string(buf[:n]))
		if m == nil || tried[m[1]] {
			continue
		}
		tried[m[1]] = true
		if d := describeIGD(m[1]); d != nil {
			return d
		}
	}
	return nil
}

func describeIGD(location string) *igd {
	hc := &http.Client{Timeout: 2 * time.Second}
	resp, err := hc.Get(location)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var root upnpRoot
	if xml.Unmarshal(body, &root) != nil {
		return nil
	}
	svc, ok := root.Device.find()
	if !ok {
		return nil
	}
	base, err := url.Parse(location)
	if err != nil {
		return nil
	}
	if root.URLBase != "" {
		if b, err := url.Parse(root.URLBase); err == nil {
			base = b
		}
	}
	ctl, err := base.Parse(svc.Control)
	if err != nil {
		return nil
	}
	host := ctl.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		host += ":80"
	}
	c, err := net.DialTimeout("udp4", host, time.Second) // no packet: just learn which of our addresses faces the router
	if err != nil {
		return nil
	}
	defer c.Close()
	la, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok {
		return nil
	}
	return &igd{control: ctl.String(), service: svc.Type, local: la.IP.String()}
}

func (g *igd) call(action string, args [][2]string) (string, error) {
	var sb strings.Builder
	for _, a := range args {
		sb.WriteString("<" + a[0] + ">" + a[1] + "</" + a[0] + ">")
	}
	body := `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:` +
		action + ` xmlns:u="` + g.service + `">` + sb.String() + `</u:` + action + `></s:Body></s:Envelope>`
	req, err := http.NewRequest(http.MethodPost, g.control, strings.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+g.service+"#"+action+`"`)
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return string(out), fmt.Errorf("upnp %s: %s", action, resp.Status)
	}
	return string(out), nil
}

var extIPRe = regexp.MustCompile(`<NewExternalIPAddress>\s*([^<\s]+)\s*</NewExternalIPAddress>`)

func (g *igd) externalIP() string {
	out, err := g.call("GetExternalIPAddress", nil)
	if err != nil {
		return ""
	}
	if m := extIPRe.FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}

func (g *igd) addMapping(ext, internal int, lease int) error {
	_, err := g.call("AddPortMapping", [][2]string{
		{"NewRemoteHost", ""}, {"NewExternalPort", strconv.Itoa(ext)}, {"NewProtocol", "UDP"},
		{"NewInternalPort", strconv.Itoa(internal)}, {"NewInternalClient", g.local}, {"NewEnabled", "1"},
		{"NewPortMappingDescription", "PIBU"}, {"NewLeaseDuration", strconv.Itoa(lease)}})
	return err
}

func (g *igd) deleteMapping(ext int) {
	g.call("DeletePortMapping", [][2]string{{"NewRemoteHost", ""}, {"NewExternalPort", strconv.Itoa(ext)}, {"NewProtocol", "UDP"}})
}

// mapPort asks the router to forward an outside UDP port to localPort. It returns the public
// "ip:port" and a function that removes the mapping, or "" when there is no usable UPnP router.
func mapPort(localPort int) (string, func()) {
	if !portmapEnabled {
		return "", nil
	}
	g := findIGD(1200 * time.Millisecond)
	if g == nil {
		return "", nil
	}
	ip := net.ParseIP(g.externalIP())
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || isCGNAT(ip) {
		return "", nil // the router itself sits behind another NAT: a mapping would not help
	}
	for try, ext := 0, localPort; try < 4; try++ {
		if try > 0 {
			ext = 20000 + rand.Intn(40000)
		}
		err := g.addMapping(ext, localPort, 3600)
		if err != nil {
			err = g.addMapping(ext, localPort, 0) // some routers only know permanent leases
		}
		if err == nil {
			port := ext
			return net.JoinHostPort(ip.String(), strconv.Itoa(port)), func() { g.deleteMapping(port) }
		}
	}
	return "", nil
}
