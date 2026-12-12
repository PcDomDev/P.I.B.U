// labsrv: a STUN server and a tiny ntfy look-alike for the NAT test lab (not shipped).
package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

func stun(ip string) {
	pc, err := net.ListenPacket("udp4", ip+":3478")
	if err != nil {
		fmt.Println("stun listen", err)
		os.Exit(1)
	}
	buf := make([]byte, 1500)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil || n < 20 || binary.BigEndian.Uint16(buf) != 0x0001 {
			continue
		}
		ua := from.(*net.UDPAddr)
		ip4 := ua.IP.To4()
		resp := make([]byte, 20+12)
		binary.BigEndian.PutUint16(resp[0:], 0x0101)
		binary.BigEndian.PutUint16(resp[2:], 12)
		copy(resp[4:20], buf[4:20])
		binary.BigEndian.PutUint16(resp[20:], 0x0020)
		binary.BigEndian.PutUint16(resp[22:], 8)
		resp[25] = 1
		binary.BigEndian.PutUint16(resp[26:], uint16(ua.Port)^0x2112)
		for i := 0; i < 4; i++ {
			resp[28+i] = ip4[i] ^ buf[4+i]
		}
		pc.WriteTo(resp, from)
	}
}

type ev struct {
	ID, Event, Topic, Message string
	Time                      int64
}

var (
	mu   sync.Mutex
	msgs = map[string][]ev{}
	subs = map[chan ev][]string{}
	seq  int
)

func main() {
	for _, ip := range strings.Split(os.Args[1], ",") {
		go stun(ip)
	}
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.Trim(r.URL.Path, "/")
		if path == "_dump" {
			mu.Lock()
			for t, m := range msgs {
				fmt.Fprintf(w, "%s %d\n", t, len(m))
			}
			mu.Unlock()
			return
		}
		if r.Method == http.MethodPost {
			fmt.Println("POST", path, time.Now().Format("15:04:05.000"))
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			seq++
			e := ev{ID: fmt.Sprint(seq), Event: "message", Topic: path, Message: string(b), Time: time.Now().Unix()}
			msgs[path] = append(msgs[path], e)
			for c, ts := range subs {
				for _, t := range ts {
					if t == path {
						select {
						case c <- e:
						default:
						}
					}
				}
			}
			mu.Unlock()
			w.Write([]byte("{}"))
			return
		}
		topics := strings.Split(strings.TrimSuffix(path, "/json"), ",")
		fmt.Println("GET", path, r.URL.RawQuery, time.Now().Format("15:04:05.000"))
		out := func(e ev) {
			line, _ := json.Marshal(map[string]any{"id": e.ID, "time": e.Time, "event": e.Event, "topic": e.Topic, "message": e.Message})
			w.Write(append(line, '\n'))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		mu.Lock()
		for _, t := range topics {
			for _, e := range msgs[t] {
				out(e)
			}
		}
		if r.URL.Query().Get("poll") == "1" {
			mu.Unlock()
			return
		}
		c := make(chan ev, 64)
		subs[c] = topics
		mu.Unlock()
		out(ev{ID: "open", Event: "open", Topic: topics[0]})
		tick := time.NewTicker(20 * time.Second)
		defer tick.Stop()
		for {
			select {
			case e := <-c:
				out(e)
			case <-tick.C:
				out(ev{ID: "ka", Event: "keepalive", Topic: topics[0]})
			case <-r.Context().Done():
				mu.Lock()
				delete(subs, c)
				mu.Unlock()
				return
			}
		}
	})
	fmt.Println("labsrv up")
	http.ListenAndServe(os.Args[2], nil)
}
